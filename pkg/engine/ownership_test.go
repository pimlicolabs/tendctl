package engine

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/pimlicolabs/tendctl/pkg/graph"
	"github.com/pimlicolabs/tendctl/pkg/resource"
	"github.com/pimlicolabs/tendctl/pkg/state"
)

func graphOf(rs ...graph.Resource) *graph.Graph { return &graph.Graph{Resources: rs} }

// Removing an adopted resource changes nothing until the config decides:
// a removed block, its block's, or the on_remove it had while it was there.
func TestRemoveAdoptedNeedsADecision(t *testing.T) {
	removed := func(from, on string) *graph.Graph {
		return &graph.Graph{Removed: []graph.Removed{{From: from, OnRemove: on}}}
	}
	for _, tc := range []struct {
		name     string
		onRemove string // on the resource, before it is removed
		after    *graph.Graph
		want     string // the plan
		host     string // what is left
	}{
		{"none", "", graphOf(), "kv.a[\"x\"]:undecided", "v1"},
		{"another address", "", removed("kv.b", graph.OnRemoveDelete), "kv.a[\"x\"]:undecided", "v1"},
		{"another key", "", removed(`kv.a["y"]`, graph.OnRemoveDelete), "kv.a[\"x\"]:undecided", "v1"},
		{"on_remove delete", graph.OnRemoveDelete, graphOf(), "kv.a[\"x\"]:delete", ""},
		{"on_remove forget", graph.OnRemoveForget, graphOf(), "kv.a[\"x\"]:forget", "v1"},
		{"removed delete", "", removed(`kv.a["x"]`, graph.OnRemoveDelete), "kv.a[\"x\"]:delete", ""},
		{"removed forget", "", removed(`kv.a["x"]`, graph.OnRemoveForget), "kv.a[\"x\"]:forget", "v1"},
		{"removed for_each block", "", removed("kv.a", graph.OnRemoveDelete), "kv.a[\"x\"]:delete", ""},
		{"removed over on_remove", graph.OnRemoveForget, removed("kv.a", graph.OnRemoveDelete), "kv.a[\"x\"]:delete", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			f.host["k1"] = "original"
			a := res(t, `a["x"]`, "k1", "v1")
			a.Lifecycle.OnRemove = tc.onRemove
			if got := actions(f.apply(a)); got != `kv.a["x"]:create(adopt)` {
				t.Fatalf("got %s", got)
			}
			p, err := f.engine.Plan(context.Background(), tc.after)
			if err != nil {
				t.Fatal(err)
			}
			if got := actions(p); got != tc.want {
				t.Fatalf("plan %s", got)
			}
			if p.Changes[0].Ownership != state.Adopted {
				t.Fatalf("change %+v", p.Changes[0])
			}
			_, err = f.engine.Apply(context.Background(), tc.after, nil)
			if undecided := strings.HasSuffix(tc.want, ":undecided"); undecided != errors.Is(err, ErrUndecided) || (!undecided && err != nil) {
				t.Fatalf("err = %v", err)
			} else if undecided && (!strings.Contains(err.Error(), `from      = kv.a["x"]`) || f.ownership(`kv.a["x"]`) != state.Adopted) {
				t.Fatalf("err = %v", err)
			}
			if f.host["k1"] != tc.host {
				t.Fatalf("host: %v", f.host)
			}
		})
	}
}

// Every decision a plan needs is listed at once, and nothing is applied,
// not even what needs none.
func TestUndecidedChangesNothing(t *testing.T) {
	f := newFixture(t)
	f.host["k1"], f.host["k2"] = "original", "original"
	f.apply(res(t, "a", "k1", "v"), res(t, "b", "k2", "v"), res(t, "c", "k3", "v"))
	f.calls = nil
	p, err := f.engine.Apply(context.Background(), graphOf(res(t, "d", "k4", "v")), nil)
	if !errors.Is(err, ErrUndecided) || len(p.Problems) != 2 || len(f.calls) != 0 {
		t.Fatalf("err %v, problems %+v, calls %v", err, p.Problems, f.calls)
	}
}

// Replacing an adopted resource removes the old one, which the resource,
// still in the config, decides.
func TestReplaceAdoptedNeedsADecision(t *testing.T) {
	for on, want := range map[string]Action{"": Undecided, graph.OnRemoveDelete: Delete, graph.OnRemoveForget: Forget} {
		f := newFixture(t)
		f.host["k1"] = "original"
		f.apply(res(t, "a", "k1", "v"))
		b := res(t, "a", "k2", "v")
		b.Lifecycle.OnRemove = on
		p := f.plan(b)
		if got := actions(p); got != "kv.a:replace" || p.Changes[0].OldAction != want {
			t.Fatalf("on_remove %q: %s, %+v", on, got, p.Changes)
		}
		if on == "" {
			if len(p.Problems) != 1 || !strings.Contains(p.Problems[0].Message, "lifecycle {") {
				t.Fatalf("problems: %+v", p.Problems)
			}
			continue
		}
		f.apply(b)
		if _, left := f.host["k1"]; left != (want == Forget) {
			t.Fatalf("on_remove %q: host %v", on, f.host)
		}
	}
}

// An on_remove added to a resource changes nothing on the host, but the plan
// says that an apply has to record it: it decides once the resource is gone.
func TestLifecycleIsRecorded(t *testing.T) {
	f := newFixture(t)
	f.host["k1"] = "original"
	a := res(t, "a", "k1", "v")
	f.apply(a)
	if p := f.plan(a); !p.Done() {
		t.Fatalf("plan %+v", p)
	}
	a.Lifecycle.OnRemove = graph.OnRemoveForget
	if p := f.plan(a); !p.Empty() || p.Done() || strings.Join(p.Unrecorded, " ") != "kv.a" {
		t.Fatalf("plan %+v", p)
	}
	f.apply(a)
	if p := f.plan(a); !p.Done() {
		t.Fatalf("plan %+v", p)
	}
	if got := actions(f.apply()); got != "kv.a:forget" {
		t.Fatalf("got %s", got)
	}
}

// prevent_destroy blocks deletes only.
func TestPreventDestroyAllowsForget(t *testing.T) {
	f := newFixture(t)
	a := res(t, "a", "k1", "v")
	a.Lifecycle.PreventDestroy = true
	f.apply(a)
	forget := &graph.Graph{Removed: []graph.Removed{{From: "kv.a", OnRemove: graph.OnRemoveForget}}}
	if got := actions(f.applyGraph(forget)); got != "kv.a:forget" || f.host["k1"] != "v" {
		t.Fatalf("got %s, host %v", got, f.host)
	}
	f.apply(a)
	forget.Removed[0].OnRemove = graph.OnRemoveDelete
	if _, err := f.engine.Plan(context.Background(), forget); err == nil {
		t.Fatal("planned a delete of a prevent_destroy resource")
	}
}

// An import block makes what is there tend's own, one tend adopted before
// too, and creates what is not there.
func TestImport(t *testing.T) {
	f := newFixture(t)
	a, b, c := res(t, "a", "k1", "v"), res(t, "b", "k2", "v"), res(t, "c", "k3", "v")
	f.host["k1"], f.host["k2"] = "original", "original"
	f.apply(a)
	g := graphOf(a, b, c)
	g.Imports = []graph.Import{{To: "kv.a"}, {To: "kv.b"}, {To: "kv.c"}}
	if got := actions(f.applyGraph(g)); got != "kv.a:import(import) kv.b:create(import) kv.c:create" {
		t.Fatalf("got %s", got)
	}
	for _, addr := range []string{"kv.a", "kv.b", "kv.c"} {
		if got := f.ownership(addr); got != state.Owned {
			t.Fatalf("%s: %s", addr, got)
		}
	}
	if p := f.applyGraph(g); !p.Empty() {
		t.Fatalf("not converged: %s", actions(p))
	}
	f.apply()
	if len(f.host) != 0 {
		t.Fatalf("host: %v", f.host)
	}

	g.Imports = []graph.Import{{To: "kv.nope"}}
	if _, err := f.engine.Plan(context.Background(), g); err == nil {
		t.Fatal("imported a resource that is not in the graph")
	}
	g.Imports = []graph.Import{{To: "kv.a", ID: "k1"}}
	if _, err := f.engine.Plan(context.Background(), g); err == nil || !strings.Contains(err.Error(), "takes no id") {
		t.Fatalf("err = %v", err)
	}
}

// tend import: an adopted record is owned at once, and what tend does not
// manage yet once the next apply takes it over.
func TestImportCommand(t *testing.T) {
	f := newFixture(t)
	a, b := res(t, `a["x"]`, "k1", "v"), res(t, `a["y"]`, "k2", "v")
	f.host["k1"], f.host["k2"] = "original", "original"
	f.apply(a)
	g := graphOf(a, b)
	got, err := f.engine.Import(context.Background(), g, graph.Import{To: "kv.a"})
	if err != nil || len(got) != 2 || got[0].Pending || !got[1].Pending {
		t.Fatalf("%+v, %v", got, err)
	}
	if f.ownership(`kv.a["x"]`) != state.Owned {
		t.Fatal("not owned")
	}
	if f.host["k2"] != "original" {
		t.Fatalf("import changed the host: %v", f.host)
	}
	if got := actions(f.apply(a, b)); got != `kv.a["y"]:create(import)` {
		t.Fatalf("got %s", got)
	}
	st, err := f.engine.Store.Load()
	if err != nil || len(st.Imports) != 0 {
		t.Fatalf("imports left: %v, %v", st.Imports, err)
	}
	for _, imp := range []graph.Import{{To: "kv.nope"}, {To: "kv.a", ID: "k1"}, {To: `kv.a["x"]`, ID: "k1"}} {
		if _, err := f.engine.Import(context.Background(), g, imp); err == nil {
			t.Fatalf("imported %+v", imp)
		}
	}
}

// kvSetting is the kv type with a setting when its value is "off", as a
// package with absent is, and always one under a key starting with "set".
type kvSetting struct{ kvImpl }

func (kvSetting) Setting(c *resource.Ctx, s *kvSpec) bool {
	return s.Value == "off" || strings.HasPrefix(s.Key, "set")
}

// A setting is never adopted, and removing it runs its Delete without a
// decision.
func TestSetting(t *testing.T) {
	f := newFixture(t)
	f.use(false, kvSetting{f.kv()})
	f.host["set"] = "original"
	a := res(t, "a", "set", "v")
	p := f.apply(a)
	if got := actions(p); got != "kv.a:create" || !p.Changes[0].Setting {
		t.Fatalf("got %s %+v", got, p.Changes)
	}
	p = f.applyGraph(graphOf())
	if got := actions(p); got != "kv.a:delete" || !p.Changes[0].Setting || p.Changes[0].Ownership != "" {
		t.Fatalf("got %s %+v", got, p.Changes)
	}
	// An import of one does nothing.
	g := graphOf(a)
	g.Imports = []graph.Import{{To: "kv.a"}}
	if got := actions(f.applyGraph(g)); got != "kv.a:create" {
		t.Fatalf("got %s", got)
	}
}

// A resource that stops being a setting is adopted when it is there, and
// one that becomes a setting needs no decision any more.
func TestSettingBecomesAResource(t *testing.T) {
	f := newFixture(t)
	f.use(false, kvSetting{f.kv()})
	f.host["k"] = "original"
	f.apply(res(t, "a", "k", "off"))
	if got := actions(f.apply(res(t, "a", "k", "on"))); got != "kv.a:update(adopt)" || f.ownership("kv.a") != state.Adopted {
		t.Fatalf("got %s, %s", got, f.ownership("kv.a"))
	}
	if p := f.plan(); len(p.Problems) != 1 {
		t.Fatalf("problems %+v", p.Problems)
	}
	f.apply(res(t, "a", "k", "off"))
	if p := f.plan(); len(p.Problems) != 0 {
		t.Fatalf("problems %+v", p.Problems)
	}
}

// kvEntry is the kv type as cron_job is: tend's own entry is found by its
// key, a mark, and one without it, at "?"+value, by its value. An import
// also finds one whose value someone changed to "by hand".
type kvEntry struct{ kvImpl }

func (k kvEntry) unmarked(s *kvSpec, imp *resource.Import) (string, bool) {
	if v, ok := k.host["?"+s.Value]; ok || imp == nil {
		return v, ok
	}
	v, ok := k.host["?by hand"]
	return v, ok
}

func (k kvEntry) Match(c *resource.Ctx, s *kvSpec, imp *resource.Import) (*kvObserved, error) {
	v, ok := k.unmarked(s, imp)
	if !ok {
		return nil, nil
	}
	return &kvObserved{Value: v}, nil
}

func (k kvEntry) Claim(c *resource.Ctx, s *kvSpec, imp *resource.Import) error {
	v, _ := k.unmarked(s, imp)
	*k.calls = append(*k.calls, "claim ?"+v)
	delete(k.host, "?"+v)
	k.host[s.Key] = v
	return nil
}

// TestMatcherFindsWhatItsRecordDescribes: an entry of tend's whose mark was
// lost by hand is found as the last apply left it, also when the config has
// changed since: the plan fails instead of making a second one, and an
// import, in the config or from tend import, takes it over and changes it.
func TestMatcherFindsWhatItsRecordDescribes(t *testing.T) {
	old := res(t, "a", "k", "v1")
	for _, tc := range []struct {
		name string
		now  graph.Resource
		plan string // with an import
		want string // the calls of its apply
	}{
		{"unchanged", old, "kv.a:import(import)", "claim ?v1"},
		{"another value", res(t, "a", "k", "v2"), "kv.a:update(import)", "claim ?v1, update k"},
		{"another key and value", res(t, "a", "k2", "v2"), "kv.a:replace(import)", "claim ?v1, create k2, delete k"},
	} {
		for _, command := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, tend import %v", tc.name, command), func(t *testing.T) {
				f := newFixture(t)
				f.use(false, kvEntry{f.kv()})
				f.apply(old)
				delete(f.host, "k")
				f.host["?v1"] = "v1"
				f.calls = nil
				p, err := f.engine.Apply(context.Background(), graphOf(tc.now), nil)
				if !errors.Is(err, ErrUndecided) || len(p.Problems) != 1 || !strings.Contains(p.Problems[0].Message, "to = kv.a") || len(f.calls) != 0 {
					t.Fatalf("err %v, plan %+v, calls %v", err, p, f.calls)
				}

				g := graphOf(tc.now)
				if command {
					got, err := f.engine.Import(context.Background(), g, graph.Import{To: "kv.a"})
					if err != nil || len(got) != 1 || !got[0].Pending {
						t.Fatalf("import: %+v, %v", got, err)
					}
				} else {
					g.Imports = []graph.Import{{To: "kv.a"}}
				}
				if got := actions(f.applyGraph(g)); got != tc.plan {
					t.Fatalf("plan %s", got)
				}
				if got := strings.Join(f.calls, ", "); got != tc.want {
					t.Fatalf("calls %s", got)
				}
				if p := f.plan(tc.now); !p.Empty() || p.HasDrift() || len(f.host) != 1 {
					t.Fatalf("not converged: %s, drift %+v, host %v", actions(p), p.Drift, f.host)
				}
			})
		}
	}

	// A value whose changes are ignored may not be as recorded.
	ignored := res(t, "a", "k", "v1")
	ignored.Lifecycle.IgnoreChanges = []string{"value"}
	for _, tc := range []struct {
		r        graph.Resource
		problems int
	}{{ignored, 1}, {old, 0}} {
		f := newFixture(t)
		f.use(false, kvEntry{f.kv()})
		f.apply(tc.r)
		delete(f.host, "k")
		f.host["?by hand"] = "by hand"
		if p := f.plan(tc.r); len(p.Problems) != tc.problems {
			t.Fatalf("problems %+v, want %d", p.Problems, tc.problems)
		}
		if tc.problems == 0 {
			continue
		}
		g := graphOf(tc.r)
		g.Imports = []graph.Import{{To: "kv.a"}}
		if got := actions(f.applyGraph(g)); got != "kv.a:import(import)" || f.host["k"] != "by hand" {
			t.Fatalf("plan %s, host %v", got, f.host)
		}
	}

	// Under a new key and value, what is like the old one is someone else's
	// while the old one has its mark.
	f := newFixture(t)
	f.use(false, kvEntry{f.kv()})
	f.apply(old)
	f.host["?v1"] = "v1"
	if got := actions(f.apply(res(t, "a", "k2", "v2"))); got != "kv.a:replace" || len(f.host) != 2 || f.host["?v1"] != "v1" {
		t.Fatalf("plan %s, host %v", got, f.host)
	}

	// With its mark in place, tend import has nothing to leave for later.
	f = newFixture(t)
	f.use(false, kvEntry{f.kv()})
	f.apply(old)
	if got, err := f.engine.Import(context.Background(), graphOf(old), graph.Import{To: "kv.a"}); err != nil || len(got) != 1 || got[0].Pending {
		t.Fatalf("import: %+v, %v", got, err)
	}
	if st, err := f.engine.Store.Load(); err != nil || len(st.Imports) != 0 {
		t.Fatalf("imports left: %v, %v", st.Imports, err)
	}
}

// kvMark is the kv type found by a mark that tend leaves, as a cron job is:
// the host's "?"+key is one like it, without the mark.
type kvMark struct{ kvImpl }

func (k kvMark) Match(c *resource.Ctx, s *kvSpec, imp *resource.Import) (*kvObserved, error) {
	key := "?" + s.Key
	if imp != nil && imp.ID != "" {
		key = imp.ID
	}
	v, ok := k.host[key]
	if !ok {
		return nil, nil
	}
	return &kvObserved{Value: v}, nil
}

func (k kvMark) Claim(c *resource.Ctx, s *kvSpec, imp *resource.Import) error {
	key := "?" + s.Key
	if imp.ID != "" {
		key = imp.ID
	}
	*k.calls = append(*k.calls, "claim "+key)
	k.host[s.Key] = k.host[key]
	delete(k.host, key)
	return nil
}

func TestMatcherNeedsAnImport(t *testing.T) {
	f := newFixture(t)
	f.use(false, kvMark{f.kv()})
	a := res(t, "a", "k", "v")
	f.host["?k"] = "old"

	p, err := f.engine.Apply(context.Background(), graphOf(a), nil)
	if !errors.Is(err, ErrUndecided) || len(p.Problems) != 1 || !strings.Contains(p.Problems[0].Message, "to = kv.a") || len(f.calls) != 0 {
		t.Fatalf("err %v, plan %+v, calls %v", err, p, f.calls)
	}

	g := graphOf(a)
	g.Imports = []graph.Import{{To: "kv.a"}}
	p = f.applyGraph(g)
	if got := actions(p); got != "kv.a:create(import)" || p.Changes[0].Diff[0].Old != "old" {
		t.Fatalf("got %s %+v", got, p.Changes)
	}
	if got := strings.Join(f.calls, ", "); got != "claim ?k, create k" {
		t.Fatalf("calls %s", got)
	}
	if p := f.applyGraph(g); !p.Empty() {
		t.Fatalf("not converged: %s", actions(p))
	}
	// Its mark says it is tend's own, also without a record.
	if err := f.engine.Store.Save(&state.State{Version: state.Version}); err != nil {
		t.Fatal(err)
	}
	if got := actions(f.apply(a)); got != "kv.a:create" || f.ownership("kv.a") != state.Owned {
		t.Fatalf("got %s, %s", got, f.ownership("kv.a"))
	}
	// Its mark lost by hand: creating it again would make a second one.
	delete(f.host, "k")
	f.host["?k"] = "v"
	if p := f.plan(a); len(p.Problems) != 1 {
		t.Fatalf("problems %+v", p.Problems)
	}
	f.calls = nil
	if got := actions(f.applyGraph(g)); got != "kv.a:import(import)" || strings.Join(f.calls, ", ") != "claim ?k" {
		t.Fatalf("got %s, calls %v", got, f.calls)
	}
	f.apply()
	if len(f.host) != 0 {
		t.Fatalf("host: %v", f.host)
	}

	// By id, from the command.
	f.host["other"] = "old"
	if _, err := f.engine.Import(context.Background(), graphOf(a), graph.Import{To: "kv.a", ID: "other"}); err != nil {
		t.Fatal(err)
	}
	if got := actions(f.apply(a)); got != "kv.a:create(import)" || f.host["k"] != "v" || len(f.host) != 1 {
		t.Fatalf("got %s, host %v", got, f.host)
	}
}

// kvChecked is the kv type whose removals the plan checks: each takes along
// what the host holds under "<key>/dep", unless a removal of that key is
// checked with it, and one whose value is "last" is refused. checked gets the
// keys of each check, those removed last with a "+".
type kvChecked struct {
	kvImpl
	checked *[]string
}

func (k kvChecked) CheckRemovals(c *resource.Ctx, specs []*kvSpec) ([]resource.RemovalCheck, error) {
	leaving := map[string]bool{}
	var keys []string
	for _, s := range specs {
		leaving[s.Key] = true
		if c.RemovedLast["kv "+s.Key] {
			keys = append(keys, s.Key+"+")
		} else {
			keys = append(keys, s.Key)
		}
	}
	*k.checked = append(*k.checked, strings.Join(keys, " "))
	checks := make([]resource.RemovalCheck, len(specs))
	for i, s := range specs {
		if s.Value == "last" {
			checks[i].Problem, checks[i].OrForget = s.Key+" is the last one", true
		}
		if s.Value == "data" {
			checks[i].Loses = s.Key + " holds data"
		}
		if dep := s.Key + "/dep"; k.host[dep] != "" && !leaving[dep] {
			checks[i].Takes = []string{dep}
		}
	}
	return checks, nil
}

// A removal that loses something for good needs a decision, also of what tend
// created: from a removed block, or from the resource when it is replaced.
func TestRemovalThatLosesData(t *testing.T) {
	f := newFixture(t)
	var checked []string
	f.use(false, kvChecked{f.kv(), &checked})
	a := res(t, "a", "k1", "data")
	f.apply(a)
	for _, tc := range []struct {
		g    *graph.Graph
		want string
	}{
		{graphOf(), "k1 holds data, which deleting it loses for good. Say what happens to it with\n  removed {"},
		{graphOf(res(t, "a", "k2", "data")), "k1 holds data, which deleting it loses for good. Say what happens to it with\n  lifecycle {"},
	} {
		if _, err := f.engine.Apply(context.Background(), tc.g, nil); !errors.Is(err, ErrUndecided) || !strings.Contains(err.Error(), tc.want) {
			t.Fatalf("err = %v", err)
		}
	}
	replaced := res(t, "a", "k2", "data")
	replaced.Lifecycle.OnRemove = graph.OnRemoveForget
	if f.apply(replaced); f.host["k1"] != "data" {
		t.Errorf("the forgotten one is gone: %v", f.host)
	}
	g := graphOf()
	g.Removed = []graph.Removed{{From: "kv.a", OnRemove: graph.OnRemoveDelete}}
	if _, err := f.engine.Apply(context.Background(), g, nil); err != nil || f.host["k2"] != "" {
		t.Errorf("not deleted: %v, host %v", err, f.host)
	}
}

// The removals of a type that checks them are checked together, in the order
// they run: those of resources that left the config, then of replaced ones.
// A refused one fails the plan and nothing is applied; what one takes along
// is listed with its change, a replace too. Nothing but a delete is checked.
func TestRemovalsAreChecked(t *testing.T) {
	f := newFixture(t)
	var checked []string
	f.use(false, kvChecked{f.kv(), &checked})
	a, b, d := res(t, "a", "k1", "v"), res(t, "b", "k2", "v"), res(t, "d", "k2/dep", "v")
	gone, last := res(t, "gone", "k3", "v"), res(t, "last", "k4", "last")
	gone.Lifecycle.OnRemove = graph.OnRemoveForget
	f.host["k1/dep"] = "installed for k1"
	f.apply(a, b, d, gone, last)
	if len(checked) != 0 {
		t.Fatalf("checked without a removal: %v", checked)
	}

	f.calls = nil
	moved := res(t, "a", "k5", "v")
	p, err := f.engine.Apply(context.Background(), graphOf(moved), nil)
	if !errors.Is(err, ErrUndecided) || !strings.Contains(err.Error(), "kv.last: k4 is the last one") || len(p.Problems) != 1 {
		t.Fatalf("err = %v, problems %+v", err, p.Problems)
	}
	if want := `k4 is the last one
To leave k4 on the host instead, set
  removed {
    from      = kv.last
    on_remove = "forget"
  }`; p.Problems[0].Message != want {
		t.Fatalf("got\n%s\nwant\n%s", p.Problems[0].Message, want)
	}
	if len(f.calls) != 0 {
		t.Fatalf("applied %v", f.calls)
	}
	if got := strings.Join(checked, ", "); got != "k4 k2/dep k2 k1+" {
		t.Fatalf("checked %s", got)
	}
	if got := actions(p); got != "kv.last:delete kv.gone:forget kv.d:delete kv.b:delete kv.a:replace" {
		t.Fatalf("got %s", got)
	}
	for _, ch := range p.Changes {
		if got, want := strings.Join(ch.Takes, " "), map[string]string{"kv.a": "k1/dep"}[ch.Address]; got != want {
			t.Errorf("%s takes %q, want %q", ch.Address, got, want)
		}
	}

	// With the refused one kept, it goes ahead; b alone takes its dep.
	f.apply(moved, last)
	f.apply(moved, last, b)
	f.host["k2/dep"] = "installed for k2"
	if p := f.apply(moved, last); actions(p) != "kv.b:delete" || strings.Join(p.Changes[0].Takes, " ") != "k2/dep" {
		t.Fatalf("got %+v", p.Changes)
	}

	// A replaced one that goes before what it triggers finds the new one there.
	checked = nil
	svc := res(t, "svc", "svc", "v")
	svc.TriggeredBy = []string{"kv.a"}
	f.plan(res(t, "a", "k6", "v"), svc, res(t, "z", "z", "v"), last)
	if got := strings.Join(checked, ", "); got != "k5+" {
		t.Fatalf("checked %s", got)
	}

	// With nothing left in the config, no removal waits for a resource.
	checked = nil
	f.plan()
	if got := strings.Join(checked, ", "); got != "k5 k4" {
		t.Fatalf("checked %s", got)
	}
}

// kvCheckedFirst is kvChecked with the old record deleted before its
// replacement is created.
type kvCheckedFirst struct{ kvChecked }

func (kvCheckedFirst) DeleteBeforeReplace() {}

// A record deleted before its replacement is created is checked too.
func TestRemovalsDeletedFirstAreChecked(t *testing.T) {
	f := newFixture(t)
	var checked []string
	f.use(false, kvCheckedFirst{kvChecked{f.kv(), &checked}})
	f.apply(res(t, "a", "k1", "last"))
	p := f.plan(res(t, "a", "k2", "v"))
	if len(p.Problems) != 1 || strings.Join(checked, ", ") != "k1" {
		t.Fatalf("problems %+v, checked %v", p.Problems, checked)
	}
	// The address is still in the config: its lifecycle decides.
	if !strings.Contains(p.Problems[0].Message, "lifecycle {\n    on_remove = \"forget\"\n  }\nin the resource.") {
		t.Fatalf("message: %s", p.Problems[0].Message)
	}
}

// kvEntryChecked is kvEntry whose removal is refused while its entry is
// there without its mark, as cron_job's is.
type kvEntryChecked struct{ kvEntry }

func (k kvEntryChecked) CheckRemovals(c *resource.Ctx, specs []*kvSpec) ([]resource.RemovalCheck, error) {
	checks := make([]resource.RemovalCheck, len(specs))
	for i, s := range specs {
		if _, ok := k.host["?"+s.Value]; ok {
			checks[i].Problem = "lost its mark"
		}
	}
	return checks, nil
}

// A replaced entry that lost its mark is a problem once, and none when an
// import gives it the mark back before it is removed; one that leaves the
// config is a problem.
func TestRemovalOfWhatAnImportTakesOver(t *testing.T) {
	f := newFixture(t)
	f.use(false, kvEntryChecked{kvEntry{f.kv()}})
	f.apply(res(t, "a", "k", "v1"))
	delete(f.host, "k")
	f.host["?v1"] = "v1"
	if p := f.plan(); len(p.Problems) != 1 || p.Problems[0].Message != "lost its mark" {
		t.Fatalf("problems %+v", p.Problems)
	}
	g := graphOf(res(t, "a", "k2", "v2"))
	if p := f.plan(g.Resources...); len(p.Problems) != 1 || p.Problems[0].Message == "lost its mark" {
		t.Fatalf("problems %+v", p.Problems)
	}
	g.Imports = []graph.Import{{To: "kv.a"}}
	if got := actions(f.applyGraph(g)); got != "kv.a:replace(import)" || len(f.host) != 1 || f.host["k2"] != "v2" {
		t.Fatalf("plan %s, host %v", got, f.host)
	}
}

// kvApplied notes the spec each Update finds in Ctx.Applied.
type kvApplied struct {
	kvImpl
	applied *[]any
}

func (k kvApplied) Update(c *resource.Ctx, s *kvSpec, o kvObserved, d kvData) error {
	*k.applied = append(*k.applied, c.Applied)
	return k.kvImpl.Update(c, s, o, d)
}

func TestUpdateKnowsTheSpecAppliedLast(t *testing.T) {
	f := newFixture(t)
	var applied []any
	f.use(false, kvApplied{f.kv(), &applied})
	f.apply(res(t, "a", "k1", "v1"))
	f.apply(res(t, "a", "k1", "v2"))
	f.apply(res(t, "a", "k1", "v3"))
	if want := []any{&kvSpec{Key: "k1", Value: "v1"}, &kvSpec{Key: "k1", Value: "v2"}}; !reflect.DeepEqual(applied, want) {
		t.Fatalf("applied %v", applied)
	}
}

// kvRecorded notes what Preview and Update find in Ctx.Applied and
// Ctx.Recorded.
type kvRecorded struct {
	kvImpl
	recorded *[]string
}

func (k kvRecorded) note(c *resource.Ctx, what string) {
	was, _ := c.Applied.(*kvSpec)
	if was == nil {
		was = &kvSpec{Value: "nothing"}
	}
	*k.recorded = append(*k.recorded, fmt.Sprint(what, " ", was.Value, " ", c.Recorded["value"]))
}

func (k kvRecorded) Preview(c *resource.Ctx, s *kvSpec) (resource.Preview, error) {
	k.note(c, "preview")
	return resource.Preview{}, nil
}

func (k kvRecorded) Create(c *resource.Ctx, s *kvSpec, o *kvObserved) (kvData, error) {
	k.note(c, "create")
	return k.kvImpl.Create(c, s, o)
}

func (k kvRecorded) Update(c *resource.Ctx, s *kvSpec, o kvObserved, d kvData) error {
	k.note(c, "update")
	return k.kvImpl.Update(c, s, o, d)
}

// An update and its preview are told what was applied last and what that left,
// not what was done by hand since. A create, also of a replaced resource and of
// one that was deleted by hand, is told nothing.
func TestUpdateKnowsWhatWasRecordedLast(t *testing.T) {
	f := newFixture(t)
	var recorded []string
	f.use(false, kvRecorded{f.kv(), &recorded})
	step := func(key, value string, want ...string) {
		t.Helper()
		recorded = nil
		if f.apply(res(t, "a", key, value)); !slices.Equal(recorded, want) {
			t.Fatalf("got %q, want %q", recorded, want)
		}
	}
	step("k1", "v1", "preview nothing <nil>", "create nothing <nil>")
	f.host["k1"] = "by hand"
	step("k1", "v2", "preview v1 v1", "update v1 v1")
	step("k2", "v3", "preview nothing <nil>", "create nothing <nil>")
	delete(f.host, "k2")
	step("k2", "v3", "preview nothing <nil>", "create nothing <nil>")
}
