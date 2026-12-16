package engine

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/pimlicolabs/tendctl/pkg/graph"
	"github.com/pimlicolabs/tendctl/pkg/resource"
	"github.com/pimlicolabs/tendctl/pkg/state"
)

// kv is a fake resource type: keys in an in-memory host.
type kvSpec struct {
	Key   string `json:"key"`
	Value string `json:"value"`
}

type kvObserved struct {
	Value string `json:"value"`
}

type kvData struct {
	Original *string `json:"original,omitempty"`
}

type kvImpl struct {
	host     map[string]string
	triggers *[]string
	// sideEffects[k] is a key that creating k also sets, as a package
	// installs a unit.
	sideEffects map[string]string
}

func (k kvImpl) ID(s *kvSpec) string { return s.Key }

func (k kvImpl) Read(c *resource.Ctx, s *kvSpec) (kvObserved, bool, error) {
	v, ok := k.host[s.Key]
	return kvObserved{Value: v}, ok, nil
}

func (k kvImpl) Desired(c *resource.Ctx, s *kvSpec) (kvObserved, error) {
	return kvObserved{Value: s.Value}, nil
}

func (k kvImpl) Create(c *resource.Ctx, s *kvSpec, existing *kvObserved) (kvData, error) {
	var d kvData
	if existing != nil {
		v := existing.Value
		d.Original = &v
	}
	k.host[s.Key] = s.Value
	if other, ok := k.sideEffects[s.Key]; ok {
		k.host[other] = "side effect"
	}
	return d, nil
}

func (k kvImpl) Update(c *resource.Ctx, s *kvSpec, _ kvObserved, _ kvData) error {
	k.host[s.Key] = s.Value
	return nil
}

func (k kvImpl) Delete(c *resource.Ctx, s *kvSpec, own state.Ownership, d kvData) error {
	if own == state.Adopted {
		k.host[s.Key] = *d.Original
		return nil
	}
	delete(k.host, s.Key)
	return nil
}

func (k kvImpl) Trigger(c *resource.Ctx, s *kvSpec) error {
	*k.triggers = append(*k.triggers, s.Key)
	return nil
}

type fixture struct {
	t           *testing.T
	host        map[string]string
	sideEffects map[string]string
	triggers    []string
	engine      *Engine
}

func newFixture(t *testing.T) *fixture {
	f := &fixture{t: t, host: map[string]string{}, sideEffects: map[string]string{}}
	typ := resource.Define[kvSpec, kvObserved, kvData]("kv", "", false, kvImpl{host: f.host, triggers: &f.triggers, sideEffects: f.sideEffects})
	f.engine = &Engine{Registry: resource.NewRegistry(typ), Store: state.Store{Dir: t.TempDir()}}
	return f
}

// res builds a kv resource: name, key, value.
func res(t *testing.T, name, key, value string) graph.Resource {
	r, err := graph.New("kv", name, kvSpec{Key: key, Value: value})
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func (f *fixture) plan(rs ...graph.Resource) *Plan {
	f.t.Helper()
	p, err := f.engine.Plan(context.Background(), &graph.Graph{Resources: rs})
	if err != nil {
		f.t.Fatal(err)
	}
	return p
}

func (f *fixture) apply(rs ...graph.Resource) *Plan {
	f.t.Helper()
	p, err := f.engine.Apply(context.Background(), &graph.Graph{Resources: rs}, nil)
	if err != nil {
		f.t.Fatal(err)
	}
	return p
}

// actions summarizes a plan as "address:action" entries.
func actions(p *Plan) string {
	var out []string
	for _, c := range p.Changes {
		s := c.Address + ":" + string(c.Action)
		if c.Adopt {
			s += "(adopt)"
		}
		out = append(out, s)
	}
	return strings.Join(out, " ")
}

func TestCreateThenConverged(t *testing.T) {
	f := newFixture(t)
	a := res(t, "a", "k1", "v1")
	if got := actions(f.apply(a)); got != "kv.a:create" {
		t.Fatalf("first apply: %s", got)
	}
	if f.host["k1"] != "v1" {
		t.Fatalf("host: %v", f.host)
	}
	if p := f.plan(a); !p.Empty() || p.HasDrift() {
		t.Fatalf("second plan not empty: %+v", p)
	}
}

func TestUpdate(t *testing.T) {
	f := newFixture(t)
	f.apply(res(t, "a", "k1", "v1"))
	p := f.apply(res(t, "a", "k1", "v2"))
	if got := actions(p); got != "kv.a:update" {
		t.Fatalf("got %s", got)
	}
	if f.host["k1"] != "v2" {
		t.Fatalf("host: %v", f.host)
	}
}

func TestDriftIsReportedAndOverwritten(t *testing.T) {
	f := newFixture(t)
	a := res(t, "a", "k1", "v1")
	f.apply(a)
	f.host["k1"] = "by hand"
	p := f.plan(a)
	if len(p.Drift) != 1 || p.Drift[0].Diff[0].New != "by hand" {
		t.Fatalf("drift: %+v", p.Drift)
	}
	if got := actions(p); got != "kv.a:update" {
		t.Fatalf("got %s", got)
	}
	f.apply(a)
	if f.host["k1"] != "v1" {
		t.Fatalf("host: %v", f.host)
	}
}

func TestIgnoreChanges(t *testing.T) {
	f := newFixture(t)
	a := res(t, "a", "k1", "v1")
	a.Lifecycle.IgnoreChanges = []string{"value"}
	f.apply(a)
	f.host["k1"] = "by hand"
	if p := f.plan(a); !p.Empty() || p.HasDrift() {
		t.Fatalf("ignored change planned: %+v", p)
	}
	// A config change to an ignored attribute is still applied.
	b := res(t, "a", "k1", "v2")
	b.Lifecycle.IgnoreChanges = []string{"value"}
	if got := actions(f.apply(b)); got != "kv.a:update" {
		t.Fatalf("got %s", got)
	}
	f.host["k1"] = "by hand again"
	if p := f.plan(b); !p.Empty() {
		t.Fatalf("ignored change planned after update: %+v", p)
	}
}

func TestRemoveOwnedDeletes(t *testing.T) {
	f := newFixture(t)
	f.apply(res(t, "a", "k1", "v1"))
	if got := actions(f.apply()); got != "kv.a:delete" {
		t.Fatalf("got %s", got)
	}
	if _, ok := f.host["k1"]; ok {
		t.Fatalf("not deleted: %v", f.host)
	}
}

func TestRemoveAdoptedRestores(t *testing.T) {
	f := newFixture(t)
	f.host["k1"] = "original"
	if got := actions(f.apply(res(t, "a", "k1", "v1"))); got != "kv.a:create(adopt)" {
		t.Fatalf("got %s", got)
	}
	f.apply()
	if f.host["k1"] != "original" {
		t.Fatalf("not restored: %v", f.host)
	}
}

func TestForget(t *testing.T) {
	f := newFixture(t)
	a := res(t, "a", "k1", "v1")
	a.Lifecycle.OnRemove = graph.OnRemoveForget
	f.apply(a)
	if got := actions(f.apply()); got != "kv.a:forget" {
		t.Fatalf("got %s", got)
	}
	if f.host["k1"] != "v1" {
		t.Fatalf("forgotten resource was touched: %v", f.host)
	}
}

func TestReplace(t *testing.T) {
	f := newFixture(t)
	f.apply(res(t, "a", "k1", "v1"))
	if got := actions(f.apply(res(t, "a", "k2", "v1"))); got != "kv.a:replace" {
		t.Fatalf("got %s", got)
	}
	if _, ok := f.host["k1"]; ok || f.host["k2"] != "v1" {
		t.Fatalf("host: %v", f.host)
	}
	if p := f.plan(res(t, "a", "k2", "v1")); !p.Empty() {
		t.Fatalf("not converged: %+v", p)
	}
}

func TestRecreateDeletedByHand(t *testing.T) {
	f := newFixture(t)
	f.host["k1"] = "original"
	a := res(t, "a", "k1", "v1")
	f.apply(a)
	delete(f.host, "k1")
	p := f.plan(a)
	if len(p.Drift) != 1 || !p.Drift[0].Gone {
		t.Fatalf("drift: %+v", p.Drift)
	}
	f.apply(a)
	// It keeps its adopted ownership: removing it restores the original.
	f.apply()
	if f.host["k1"] != "original" {
		t.Fatalf("host: %v", f.host)
	}
}

func TestTriggers(t *testing.T) {
	f := newFixture(t)
	svc := func() graph.Resource {
		s := res(t, "svc", "svc", "on")
		s.Triggers = []string{"kv.conf"}
		return s
	}
	f.apply(res(t, "conf", "conf", "v1"), svc())
	if len(f.triggers) != 0 {
		t.Fatalf("triggered on create: %v", f.triggers)
	}
	p := f.apply(res(t, "conf", "conf", "v2"), svc())
	if got := actions(p); got != "kv.conf:update kv.svc:trigger" {
		t.Fatalf("got %s", got)
	}
	if len(f.triggers) != 1 {
		t.Fatalf("triggers: %v", f.triggers)
	}
	f.apply(res(t, "conf", "conf", "v2"), svc())
	if len(f.triggers) != 1 {
		t.Fatalf("triggered without change: %v", f.triggers)
	}
}

func TestDeleteOrderReversesDependencies(t *testing.T) {
	f := newFixture(t)
	var order []string
	f.engine.OnEvent = func(e Event) {
		if e.Kind == "start" {
			order = append(order, e.Address)
		}
	}
	base := res(t, "base", "base", "1")
	top := res(t, "top", "top", "1")
	top.DependsOn = []string{"kv.base"}
	f.apply(base, top)
	order = nil
	f.apply()
	if strings.Join(order, " ") != "kv.top kv.base" {
		t.Fatalf("delete order: %v", order)
	}
}

func TestApprovedPlanMustMatch(t *testing.T) {
	f := newFixture(t)
	a := res(t, "a", "k1", "v1")
	approved := f.plan(a)
	f.host["k1"] = "appeared meanwhile"
	_, err := f.engine.Apply(context.Background(), &graph.Graph{Resources: []graph.Resource{a}}, approved)
	if !errors.Is(err, ErrPlanChanged) {
		t.Fatalf("err = %v", err)
	}
	// The error says what differs: the create became an adoption.
	if !strings.Contains(err.Error(), `change kv.a: adopt was (none), now true`) {
		t.Fatalf("err does not say what differs: %v", err)
	}
	if f.host["k1"] != "appeared meanwhile" {
		t.Fatal("applied a plan that no longer matched")
	}
}

func TestPreventDestroy(t *testing.T) {
	f := newFixture(t)
	a := res(t, "a", "k1", "v1")
	a.Lifecycle.PreventDestroy = true
	f.apply(a)
	if _, err := f.engine.Plan(context.Background(), &graph.Graph{}); err == nil {
		t.Fatal("planned a delete of a prevent_destroy resource")
	}
	if _, err := f.engine.Plan(context.Background(), &graph.Graph{Resources: []graph.Resource{res(t, "a", "k2", "v1")}}); err == nil {
		t.Fatal("planned a replace of a prevent_destroy resource")
	}
}

func TestRenameMovesTheRecord(t *testing.T) {
	f := newFixture(t)
	f.host["k1"] = "original"
	f.apply(res(t, "old", "k1", "v1"))
	p := f.apply(res(t, "new", "k1", "v1"))
	if got := actions(p); got != "kv.new:move" {
		t.Fatalf("got %s", got)
	}
	if p.Changes[0].MovedFrom != "kv.old" || f.host["k1"] != "v1" {
		t.Fatalf("plan %+v, host %v", p.Changes, f.host)
	}
	// The record kept its ownership: removing it restores the original.
	f.apply()
	if f.host["k1"] != "original" {
		t.Fatalf("host: %v", f.host)
	}
}

func TestRenameWithChange(t *testing.T) {
	f := newFixture(t)
	f.apply(res(t, "old", "k1", "v1"))
	p := f.apply(res(t, "new", "k1", "v2"))
	if got := actions(p); got != "kv.new:update" || p.Changes[0].MovedFrom != "kv.old" {
		t.Fatalf("got %s %+v", got, p.Changes)
	}
	if f.host["k1"] != "v2" {
		t.Fatalf("host: %v", f.host)
	}
}

func TestRemovedTriggerFiresAfterItIsDeleted(t *testing.T) {
	f := newFixture(t)
	var order []string
	f.engine.OnEvent = func(e Event) {
		if e.Kind == "start" {
			order = append(order, e.Address+":"+string(e.Action))
		}
	}
	svc := func(triggers ...string) graph.Resource {
		s := res(t, "svc", "svc", "on")
		s.Triggers = triggers
		return s
	}
	f.apply(res(t, "site1", "site1", "v"), res(t, "site2", "site2", "v"), svc("kv.site1", "kv.site2"))
	order = nil
	p := f.apply(res(t, "site1", "site1", "v"), svc("kv.site1"))
	if got := actions(p); got != "kv.site2:delete kv.svc:trigger" {
		t.Fatalf("plan: %s", got)
	}
	if strings.Join(order, " ") != "kv.site2:delete kv.svc:trigger" || len(f.triggers) != 1 {
		t.Fatalf("order %v, triggers %v", order, f.triggers)
	}
	if p := f.plan(res(t, "site1", "site1", "v"), svc("kv.site1")); !p.Empty() {
		t.Fatalf("not converged: %s", actions(p))
	}
}

func TestTriggerActionFiresTriggers(t *testing.T) {
	f := newFixture(t)
	mid := func() graph.Resource {
		m := res(t, "mid", "mid", "v")
		m.Triggers = []string{"kv.src"}
		return m
	}
	top := func() graph.Resource {
		s := res(t, "top", "top", "v")
		s.Triggers = []string{"kv.mid"}
		return s
	}
	f.apply(res(t, "src", "src", "v1"), mid(), top())
	p := f.apply(res(t, "src", "src", "v2"), mid(), top())
	if got := actions(p); got != "kv.src:update kv.mid:trigger kv.top:trigger" {
		t.Fatalf("plan: %s", got)
	}
	if strings.Join(f.triggers, " ") != "mid top" {
		t.Fatalf("triggers: %v", f.triggers)
	}
}

func TestOwnershipFollowsThePlan(t *testing.T) {
	f := newFixture(t)
	// Creating pkg brings unit into being; unit was not there when the plan
	// was made, so tend owns it and removing it deletes it.
	f.sideEffects["pkg"] = "unit"
	pkg := res(t, "pkg", "pkg", "installed")
	unit := res(t, "unit", "unit", "on")
	unit.DependsOn = []string{"kv.pkg"}
	if got := actions(f.apply(pkg, unit)); got != "kv.pkg:create kv.unit:create" {
		t.Fatalf("plan: %s", got)
	}
	f.apply(pkg)
	if _, ok := f.host["unit"]; ok {
		t.Fatalf("unit was restored instead of deleted: %v", f.host)
	}
}

func TestManualChangeToTheNewConfigIsAccepted(t *testing.T) {
	f := newFixture(t)
	f.apply(res(t, "a", "k1", "v1"))
	f.host["k1"] = "v2" // by hand, to what the config is about to say
	p := f.apply(res(t, "a", "k1", "v2"))
	if !p.Empty() || !p.HasDrift() {
		t.Fatalf("plan: %+v", p)
	}
	if p := f.plan(res(t, "a", "k1", "v2")); p.HasDrift() {
		t.Fatalf("drift reported again: %+v", p.Drift)
	}
}

func TestOwnMakesRemovalDelete(t *testing.T) {
	f := newFixture(t)
	f.host["k1"] = "set up by another tool"
	f.host["k2"] = "shipped with the OS"
	f.apply(res(t, "a", "k1", "v1"), res(t, "b", "k2", "v2"))
	changed, err := f.engine.Own(context.Background(), []string{"kv.a"})
	if err != nil || strings.Join(changed, " ") != "kv.a" {
		t.Fatalf("own: %v %v", changed, err)
	}
	if again, err := f.engine.Own(context.Background(), []string{"kv.a"}); err != nil || len(again) != 0 {
		t.Fatalf("owning twice: %v %v", again, err)
	}
	if _, err := f.engine.Own(context.Background(), []string{"kv.nope"}); err == nil {
		t.Fatal("owned a resource that is not managed")
	}
	f.apply()
	if _, ok := f.host["k1"]; ok || f.host["k2"] != "shipped with the OS" {
		t.Fatalf("host: %v", f.host)
	}
}
