package engine

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"sort"
	"strings"
	"testing"

	"github.com/pimlicolabs/tendctl/pkg/graph"
	"github.com/pimlicolabs/tendctl/pkg/resource"
	"github.com/pimlicolabs/tendctl/pkg/state"
)

// kv is a fake resource type: keys in an in-memory host.
type kvSpec struct {
	Key   string `hcl:"key" json:"key"`
	Value string `hcl:"value" json:"value"`
	// Attributes is optional: an observed attribute only when it is set.
	Attributes []string `hcl:"attributes,optional" json:"attributes,omitempty"`
}

type kvObserved struct {
	Value      string   `json:"value"`
	Attributes []string `json:"attributes,omitempty"`
}

type kvData struct{}

type kvImpl struct {
	host     map[string]string
	triggers *[]string
	// sideEffects[k] is a key that creating k also sets, as a package
	// installs a unit.
	sideEffects map[string]string
	// attrs holds each key's attributes on the host.
	attrs map[string][]string
	// calls logs creates, updates and deletes; reads counts Reads; onRead
	// sees each Read's context.
	calls  *[]string
	reads  *int
	onRead func(c *resource.Ctx, s *kvSpec)
}

func (kvImpl) Systems() []string { return everySystem }

func (k kvImpl) ID(s *kvSpec) string { return s.Key }

func (k kvImpl) Read(c *resource.Ctx, s *kvSpec) (kvObserved, bool, error) {
	*k.reads++
	if k.onRead != nil {
		k.onRead(c, s)
	}
	if s.Value == "unreadable" {
		return kvObserved{}, false, errors.New("cannot read")
	}
	v, ok := k.host[s.Key]
	o := kvObserved{Value: v}
	if s.Attributes != nil {
		o.Attributes = k.attrs[s.Key]
	}
	return o, ok, nil
}

func (k kvImpl) Desired(c *resource.Ctx, s *kvSpec) (kvObserved, error) {
	return kvObserved{Value: s.Value, Attributes: s.Attributes}, nil
}

func (k kvImpl) set(s *kvSpec) {
	k.host[s.Key] = s.Value
	if s.Attributes != nil {
		k.attrs[s.Key] = s.Attributes
	}
}

func (k kvImpl) Create(c *resource.Ctx, s *kvSpec, existing *kvObserved) (kvData, error) {
	*k.calls = append(*k.calls, "create "+s.Key)
	k.set(s)
	if other, ok := k.sideEffects[s.Key]; ok {
		k.host[other] = "side effect"
	}
	return kvData{}, nil
}

func (k kvImpl) Update(c *resource.Ctx, s *kvSpec, _ kvObserved, _ kvData) error {
	*k.calls = append(*k.calls, "update "+s.Key)
	k.set(s)
	return nil
}

func (k kvImpl) Delete(c *resource.Ctx, s *kvSpec, d kvData) error {
	*k.calls = append(*k.calls, "delete "+s.Key)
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
	attrs       map[string][]string
	triggers    []string
	calls       []string
	reads       int
	engine      *Engine
}

func newFixture(t *testing.T) *fixture {
	f := &fixture{t: t, host: map[string]string{}, sideEffects: map[string]string{}, attrs: map[string][]string{}}
	f.engine = &Engine{Store: state.Store{Dir: t.TempDir()}}
	f.use(false, f.kv())
	return f
}

// kv is the fake type's implementation on the fixture's host.
func (f *fixture) kv() kvImpl {
	return kvImpl{host: f.host, triggers: &f.triggers, sideEffects: f.sideEffects, attrs: f.attrs, calls: &f.calls, reads: &f.reads}
}

// use registers impl as the type "kv".
func (f *fixture) use(claimsPath bool, impl resource.Impl[kvSpec, kvObserved, kvData]) {
	f.engine.Registry = resource.NewRegistry(resource.Define[kvSpec, kvObserved, kvData]("kv", "", claimsPath, impl))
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

// applyGraph applies a graph with more than resources.
func (f *fixture) applyGraph(g *graph.Graph) *Plan {
	f.t.Helper()
	p, err := f.engine.Apply(context.Background(), g, nil)
	if err != nil {
		f.t.Fatal(err)
	}
	return p
}

// ownership is that of the record at addr.
func (f *fixture) ownership(addr string) state.Ownership {
	f.t.Helper()
	st, err := f.engine.Store.Load()
	if err != nil {
		f.t.Fatal(err)
	}
	if st.Resources[addr] == nil {
		f.t.Fatalf("no record of %s", addr)
	}
	return st.Resources[addr].Ownership
}

// actions summarizes a plan as "address:action" entries.
func actions(p *Plan) string {
	var out []string
	for _, c := range p.Changes {
		s := c.Address + ":" + string(c.Action)
		if c.Adopt {
			s += "(adopt)"
		}
		if c.Import {
			s += "(import)"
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

// convergingKV is kv whose Update records the observation it converges
// from.
type convergingKV struct {
	kvImpl
	current *[]kvObserved
}

func (k convergingKV) Update(c *resource.Ctx, s *kvSpec, current kvObserved, d kvData) error {
	*k.current = append(*k.current, current)
	return k.kvImpl.Update(c, s, current, d)
}

// An update of another attribute leaves an ignored one as it is: Update
// sees it at its desired value. One the config changed, Update sees as the
// host has it.
func TestIgnoreChangesSettledForUpdate(t *testing.T) {
	f := newFixture(t)
	var current []kvObserved
	f.use(false, convergingKV{f.kv(), &current})
	spec := func(value string, attrs []string) graph.Resource {
		r, err := graph.New("kv", "a", kvSpec{Key: "k1", Value: value, Attributes: attrs})
		if err != nil {
			t.Fatal(err)
		}
		r.Lifecycle.IgnoreChanges = []string{"attributes"}
		return r
	}
	for i, c := range []struct {
		before, after []string
		// want is what Update converges from, after the hand change.
		want kvObserved
	}{
		// Not changed by the config: its desired value.
		{[]string{"x"}, []string{"x"}, kvObserved{Attributes: []string{"x"}}},
		// Changed by the config: as the host has it.
		{[]string{"x"}, []string{"y"}, kvObserved{Attributes: []string{"by hand"}}},
	} {
		c.want.Value = fmt.Sprint("a", i)
		f.apply(spec(c.want.Value, c.before))
		f.attrs["k1"] = []string{"by hand"}
		current = nil
		if got := actions(f.apply(spec(fmt.Sprint("b", i), c.after))); got != "kv.a:update" {
			t.Fatalf("%d: got %s", i, got)
		}
		if len(current) != 1 || !reflect.DeepEqual(current[0], c.want) {
			t.Errorf("%d: Update converged from %+v, want %+v", i, current, c.want)
		}
	}
}

// settingKV is kv whose Create of the key "maker" gives the key "k1"
// attributes, and whose Update records what it converges from and what it is
// told is ignored.
type settingKV struct {
	observingKV
	ignored *[]map[string]any
}

func (k settingKV) Create(c *resource.Ctx, s *kvSpec, existing *kvObserved) (kvData, error) {
	if s.Key == "maker" {
		k.attrs["k1"] = []string{"made"}
	}
	return k.kvImpl.Create(c, s, existing)
}

func (k settingKV) Update(c *resource.Ctx, s *kvSpec, current kvObserved, d kvData) error {
	*k.ignored = append(*k.ignored, c.Ignored)
	return k.observingKV.Update(c, s, current, d)
}

// An ignored attribute that neither the host nor the config has when the plan
// is made is ignored all the same by the update, when an earlier resource of
// the run gave the host one. One that is not ignored, the update sees.
func TestIgnoreChangesOfAnAttributeMadeInTheRun(t *testing.T) {
	made := kvObserved{Value: "v1", Attributes: []string{"made"}}
	for _, tc := range []struct {
		ignore  []string
		current kvObserved
		ignored map[string]any
	}{
		{[]string{"attributes"}, kvObserved{Value: "v1"}, map[string]any{"attributes": nil}},
		{[]string{"all"}, kvObserved{Value: "v1"}, map[string]any{"attributes": nil}},
		{nil, made, nil},
		{[]string{"value"}, made, nil}, // changed by the config
	} {
		f := newFixture(t)
		var current []kvObserved
		var ignored []map[string]any
		f.use(false, settingKV{observingKV{convergingKV{f.kv(), &current}}, &ignored})
		a := func(value string) graph.Resource {
			r := res(t, "a", "k1", value)
			r.DependsOn = []string{"kv.maker"}
			r.Lifecycle.IgnoreChanges = tc.ignore
			return r
		}
		first := a("v1")
		first.DependsOn = nil
		f.apply(first)
		if got := actions(f.apply(res(t, "maker", "maker", "x"), a("v2"))); got != "kv.maker:create kv.a:update" {
			t.Fatalf("%v: got %s", tc.ignore, got)
		}
		if want := []kvObserved{tc.current}; !reflect.DeepEqual(current, want) {
			t.Errorf("%v: Update converged from %+v, want %+v", tc.ignore, current, want)
		}
		if want := []map[string]any{tc.ignored}; !reflect.DeepEqual(ignored, want) {
			t.Errorf("%v: Update told %v, want %v", tc.ignore, ignored, want)
		}
	}
}

// previewedKV shows, as the text of a change, what its Preview is told is
// ignored.
type previewedKV struct{ kvImpl }

func (k previewedKV) Preview(c *resource.Ctx, s *kvSpec) (resource.Preview, error) {
	return resource.Preview{TextDiff: fmt.Sprint(c.Ignored)}, nil
}

// A preview is told what the update leaves alone: what the lifecycle ignores
// and the config did not change, and nothing where the resource is made.
func TestIgnoreChangesForPreview(t *testing.T) {
	f := newFixture(t)
	f.use(false, previewedKV{f.kv()})
	spec := func(value string, attrs ...string) graph.Resource {
		r, err := graph.New("kv", "a", kvSpec{Key: "k1", Value: value, Attributes: attrs})
		if err != nil {
			t.Fatal(err)
		}
		r.Lifecycle.IgnoreChanges = []string{"value"}
		return r
	}
	step := func(p *Plan, action, told string) {
		t.Helper()
		if got := actions(p); got != action || p.Changes[0].TextDiff != told {
			t.Fatalf("got %s, told %+v; want %s, told %s", got, p.Changes, action, told)
		}
	}
	step(f.apply(spec("v1", "x")), "kv.a:create", "map[]")
	f.host["k1"] = "by hand"
	step(f.apply(spec("v1", "y")), "kv.a:update", "map[value:v1]")
	step(f.plan(spec("v2", "z")), "kv.a:update", "map[]")
	delete(f.host, "k1")
	step(f.plan(spec("v1", "z")), "kv.a:create", "map[]")
}

// unsettledKV shows, as the text of a change, whether its Preview is told that
// what it depends on changes too. It takes no value "bad".
type unsettledKV struct{ kvImpl }

func (k unsettledKV) Preview(c *resource.Ctx, s *kvSpec) (resource.Preview, error) {
	if s.Value == "bad" {
		return resource.Preview{}, errors.New("cannot be bad")
	}
	return resource.Preview{TextDiff: fmt.Sprint(c.Unsettled)}, nil
}

// A preview is told when something that the resource depends on changes on the
// host before it, directly or not, also when that only runs its trigger action.
func TestPreviewUnsettled(t *testing.T) {
	f := newFixture(t)
	f.use(false, unsettledKV{f.kv()})
	after := func(r graph.Resource, on ...string) graph.Resource {
		r.DependsOn = on
		return r
	}
	src, other := res(t, "src", "src", "v1"), res(t, "other", "other", "v1")
	pkg := func(value string) graph.Resource {
		r := res(t, "pkg", "pkg", value)
		r.TriggeredBy = []string{"kv.src"}
		return r
	}
	mid := after(res(t, "mid", "mid", "v1"), "kv.pkg")
	svc := func(value string) graph.Resource { return after(res(t, "svc", "svc", value), "kv.mid") }
	f.apply(src, pkg("v1"), mid, other, svc("v1"))

	alone := pkg("v1")
	alone.TriggeredBy = nil
	f.host["there"] = "v1"
	adopted := after(res(t, "svc", "svc", "v2"), "kv.there")
	for _, tc := range []struct {
		name, plan, told string
		rs               []graph.Resource
	}{
		{"nothing else changes", "kv.svc:update", "false", []graph.Resource{src, pkg("v1"), mid, other, svc("v2")}},
		{"what it depends on through another", "kv.pkg:update kv.svc:update", "true", []graph.Resource{src, pkg("v2"), mid, other, svc("v2")}},
		{"what it does not depend on", "kv.other:update kv.svc:update", "false", []graph.Resource{src, pkg("v1"), mid, res(t, "other", "other", "v2"), svc("v2")}},
		{"a removal triggers what it depends on", "kv.src:delete kv.pkg:trigger kv.svc:update", "true", []graph.Resource{alone, mid, other, svc("v2")}},
		{"what it depends on is adopted as it is", "kv.there:create(adopt) kv.svc:update", "false", []graph.Resource{src, pkg("v1"), mid, other, res(t, "there", "there", "v1"), adopted}},
	} {
		p := f.plan(tc.rs...)
		if got := actions(p); got != tc.plan {
			t.Fatalf("%s: got %s, want %s", tc.name, got, tc.plan)
		}
		if got := p.Changes[len(p.Changes)-1].TextDiff; got != tc.told {
			t.Errorf("%s: told %s, want %s", tc.name, got, tc.told)
		}
	}
	// What Preview refuses reads as what Desired does.
	if _, err := f.engine.Plan(t.Context(), &graph.Graph{Resources: []graph.Resource{res(t, "a", "a", "bad")}}); err == nil || err.Error() != "kv.a: cannot be bad" {
		t.Errorf("got %v", err)
	}
}

// unsettledLast is an unsettledKV that is deleted only once nothing uses it.
type unsettledLast struct{ unsettledKV }

func (unsettledLast) DeleteLast() {}

// What changes only after the resource is no reason to doubt what its preview
// finds: here one of the module that it depends on, which goes later.
func TestPreviewBeforeWhatChangesLater(t *testing.T) {
	f := newFixture(t)
	f.use(false, unsettledLast{unsettledKV{f.kv()}})
	in := func(name string) graph.Resource {
		r := res(t, name, name, "v1")
		r.Module = "module.m"
		return r
	}
	svc := func(value string) graph.Resource {
		r := res(t, "svc", "svc", value)
		r.DependsOn = []string{"module.m"}
		return r
	}
	watch := res(t, "watch", "watch", "v1")
	watch.TriggeredBy = []string{"module.m"}
	f.apply(in("stays"), in("goes"), svc("v1"), watch)

	p := f.plan(in("stays"), svc("v2"), watch)
	if got, want := actions(p), "kv.svc:update module.m.kv.goes:delete kv.watch:trigger"; got != want {
		t.Fatalf("got %s, want %s", got, want)
	}
	if got := p.Changes[0].TextDiff; got != "false" {
		t.Errorf("told %s", got)
	}
}

// triggeredKV records what each trigger is told is ignored.
type triggeredKV struct {
	kvImpl
	ignored *[]map[string]any
}

func (k triggeredKV) Trigger(c *resource.Ctx, s *kvSpec) error {
	*k.ignored = append(*k.ignored, c.Ignored)
	return nil
}

// A trigger's action is told which attributes the lifecycle ignores, but
// for one the config changed, also when nothing on the host differs.
func TestIgnoreChangesForTrigger(t *testing.T) {
	f := newFixture(t)
	var ignored []map[string]any
	f.use(false, triggeredKV{f.kv(), &ignored})
	svc := func(value string, ignore ...string) graph.Resource {
		r := res(t, "svc", "svc", value)
		r.TriggeredBy = []string{"kv.conf"}
		r.Lifecycle.IgnoreChanges = ignore
		return r
	}
	f.apply(res(t, "conf", "conf", "v0"), svc("on"))
	for i, c := range []struct {
		svc  graph.Resource
		want map[string]any
	}{
		{svc("on"), map[string]any{}},
		{svc("on", "value"), map[string]any{"value": "on"}},
		{svc("off", "value"), map[string]any{}},
	} {
		ignored = nil
		f.apply(res(t, "conf", "conf", fmt.Sprint("v", i+1)), c.svc)
		if len(ignored) != 1 || !reflect.DeepEqual(ignored[0], c.want) {
			t.Errorf("%d: told %v, want %v", i, ignored, c.want)
		}
	}
}

// lookingKV records what each Read of the key "k2" is told that "k1" ignores.
type lookingKV struct {
	kvImpl
	told *[]map[string]any
}

func (k lookingKV) Read(c *resource.Ctx, s *kvSpec) (kvObserved, bool, error) {
	if s.Key == "k2" {
		*k.told = append(*k.told, c.Ignoring["kv k1"])
	}
	return k.kvImpl.Read(c, s)
}

// A resource is told what those before it leave alone when they are updated: what
// their lifecycles ignore and the config did not change, and nothing for one that is
// made.
func TestIgnoringOfAnother(t *testing.T) {
	f := newFixture(t)
	var told []map[string]any
	f.use(false, lookingKV{f.kv(), &told})
	step := func(value string, want map[string]any) {
		t.Helper()
		a, b := res(t, "a", "k1", value), res(t, "b", "k2", "v")
		a.Lifecycle.IgnoreChanges = []string{"value"}
		b.DependsOn = []string{"kv.a"}
		told = nil
		f.apply(a, b)
		if len(told) == 0 {
			t.Fatalf("%s: not read", value)
		}
		for _, got := range told {
			if !reflect.DeepEqual(got, want) {
				t.Errorf("%s: told %v, want %v", value, got, want)
			}
		}
	}
	step("v1", nil)
	f.host["k1"] = "by hand"
	step("v1", map[string]any{"value": "v1"})
	step("v2", map[string]any{})
}

// observingKV is convergingKV whose Read observes the key's attributes
// whatever the spec says, while Desired leaves them out when the spec has
// none, as user's groups = [] does.
type observingKV struct{ convergingKV }

func (k observingKV) Read(c *resource.Ctx, s *kvSpec) (kvObserved, bool, error) {
	o, ok, err := k.kvImpl.Read(c, s)
	o.Attributes = k.attrs[s.Key]
	return o, ok, err
}

// An ignored attribute that Desired leaves out stays ignored after a hand
// change: through an apply that changes nothing, and through an update of
// another attribute, which sees it as absent.
func TestIgnoreChangesOfAnAttributeDesiredLeavesOut(t *testing.T) {
	f := newFixture(t)
	var current []kvObserved
	f.use(false, observingKV{convergingKV{f.kv(), &current}})
	spec := func(value string) graph.Resource {
		r := res(t, "a", "k1", value)
		r.Lifecycle.IgnoreChanges = []string{"attributes"}
		return r
	}
	f.apply(spec("v1"))
	f.attrs["k1"] = []string{"by hand"}
	for _, value := range []string{"v1", "v1", "v2", "v2"} {
		f.apply(spec(value))
		if p := f.plan(spec(value)); !p.Empty() || p.HasDrift() {
			t.Fatalf("%s: the attribute changed by hand is planned: %+v", value, p)
		}
	}
	if want := []kvObserved{{Value: "v1"}}; !reflect.DeepEqual(current, want) {
		t.Errorf("Update converged from %+v, want %+v", current, want)
	}
}

func TestIndependentStates(t *testing.T) {
	f := newFixture(t)
	base := f.engine.Store
	app, err := state.NewStore(base.Dir, "apps")
	if err != nil {
		t.Fatal(err)
	}
	file := res(t, "same", "file", "one")
	approved := f.plan(file)
	f.engine.Store = app
	g := &graph.Graph{Resources: []graph.Resource{file}}
	if _, err := f.engine.Apply(t.Context(), g, approved); !errors.Is(err, ErrPlanChanged) || len(f.host) != 0 {
		t.Fatalf("applied a different state's plan: %v, host %v", err, f.host)
	}
	if got := f.engine.providerHost(); got.Dir != filepath.Join(app.Dir, "providers") || got.DataDir != filepath.Join(app.Dir, "data") {
		t.Fatalf("provider files outside the named state: %+v", got)
	}
	f.apply(file)
	f.engine.Store = base
	if !f.plan().Done() {
		t.Fatal("the default state saw a record from apps")
	}
	// Overlap is allowed. The next plan in apps sees the other writer's drift.
	f.apply(res(t, "same", "file", "two"))
	f.engine.Store = app
	if p := f.plan(file); p.State != "apps" || !p.HasDrift() || actions(p) != "kv.same:update" {
		t.Fatalf("expected drift in apps: %+v", p)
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
	if got := f.ownership("kv.a"); got != state.Adopted {
		t.Fatalf("ownership %s", got)
	}
	delete(f.host, "k1")
	p := f.plan(a)
	if len(p.Drift) != 1 || !p.Drift[0].Gone {
		t.Fatalf("drift: %+v", p.Drift)
	}
	f.apply(a)
	// tend made it this time: it is tend's own, and removing it deletes it.
	f.apply()
	if len(f.host) != 0 {
		t.Fatalf("host: %v", f.host)
	}
}

func TestTriggers(t *testing.T) {
	f := newFixture(t)
	svc := func() graph.Resource {
		s := res(t, "svc", "svc", "on")
		s.TriggeredBy = []string{"kv.conf"}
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

// Removal undoes resources in reverse of the order tend created or
// adopted them, unless a dependency says otherwise; recreating or updating
// a resource keeps its place.
func TestDeleteOrderReversesCreation(t *testing.T) {
	f := newFixture(t)
	var order []string
	f.engine.OnEvent = func(e Event) {
		if e.Kind == "start" && e.Action == Delete {
			order = append(order, e.Address)
		}
	}
	a, b, c := res(t, "a", "a", "1"), res(t, "b", "b", "1"), res(t, "c", "c", "1")
	f.apply(a, b)
	f.apply(c, a, b)
	delete(f.host, "a")
	f.apply(c, a, b)
	f.apply(c, a, res(t, "b", "b", "2"))
	if got := actions(f.plan()); got != "kv.c:delete kv.b:delete kv.a:delete" {
		t.Fatalf("plan: %s", got)
	}
	f.apply()
	if got := strings.Join(order, " "); got != "kv.c kv.b kv.a" {
		t.Fatalf("delete order: %s", got)
	}

	// A dependency added since comes first: x depends on y, made after it.
	x, y := res(t, "x", "x", "1"), res(t, "y", "y", "1")
	f.apply(x, y)
	x.DependsOn = []string{"kv.y"}
	f.apply(x, y)
	order = nil
	f.apply()
	if got := strings.Join(order, " "); got != "kv.x kv.y" {
		t.Fatalf("delete order: %s", got)
	}
}

// TestDeleteOrderRemovesWhatIsInsideFirst: a path is removed before the
// directories that hold it, whose removal deletes it too. depends_on still
// counts, and records of types that do not claim their path are ordered by
// depends_on alone; the rest go in reverse creation order.
func TestDeleteOrderRemovesWhatIsInsideFirst(t *testing.T) {
	for claims, want := range map[bool]string{
		true:  "kv.d kv.c kv.b kv.a kv.e",
		false: "kv.e kv.d kv.c kv.b kv.a",
	} {
		f := newFixture(t)
		f.use(claims, f.kv())
		var order []string
		f.engine.OnEvent = func(e Event) {
			if e.Kind == "start" {
				order = append(order, e.Address)
			}
		}
		beside := res(t, "d", "/srv/dx", "1")
		beside.DependsOn = []string{"kv.a"}
		f.apply(res(t, "a", "/srv/d", "1"), res(t, "b", "/srv/d/sub", "1"), res(t, "c", "/srv/d/sub/f", "1"), beside, res(t, "e", "/", "1"))
		order = nil
		p := f.apply()
		if got := strings.Join(order, " "); got != want {
			t.Errorf("claims path %v: delete order %s, want %s", claims, got, want)
		}
		if got := actions(p); got != strings.ReplaceAll(want, " ", ":delete ")+":delete" {
			t.Errorf("claims path %v: plan %s", claims, got)
		}
	}
}

// TestDeleteOrderRemovesKeptPathsFirst: a type that edits files inside a
// directory (a PathKeeper) is removed before the directory, by the paths of
// the spec it was last applied with.
func TestDeleteOrderRemovesKeptPathsFirst(t *testing.T) {
	f := newFixture(t)
	f.engine.Registry = resource.NewRegistry(
		resource.Define[kvSpec, kvObserved, kvData]("dir", "", true, f.kv()),
		resource.Define[kvSpec, kvObserved, kvData]("edit", "", false, kvPaths{f.kv()}),
	)
	var order []string
	f.engine.OnEvent = func(e Event) {
		if e.Kind == "start" {
			order = append(order, e.Address)
		}
	}
	at := func(typ, name, key string) graph.Resource {
		r, err := graph.New(typ, name, kvSpec{Key: key, Value: "1"})
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	// The edits keep /x/k and /x/l, inside dir.a; nothing is in dir.d.
	f.apply(at("dir", "a", "/x"), at("edit", "b", "k"), at("dir", "d", "/y"), at("edit", "c", "l"))
	order = nil
	f.apply()
	if got := strings.Join(order, " "); got != "edit.c dir.d edit.b dir.a" {
		t.Fatalf("delete order %s", got)
	}
}

// TestDeleteOrderReachesReplacedRecords: a resource that moves out of a
// directory leaving the config has its old path removed before the
// directory, though the directory leaves first and the old path is
// otherwise removed after its replacement exists. The directory's removal
// would delete what is in it. A replaced record nothing
// leaving waits for is still removed after its replacement.
func TestDeleteOrderReachesReplacedRecords(t *testing.T) {
	f := newFixture(t)
	f.use(true, f.kv())
	f.apply(res(t, "d", "/srv/d", "1"), res(t, "f", "/srv/d/f", "1"), res(t, "g", "/srv/g", "1"))
	f.calls = nil
	p := f.apply(res(t, "f", "/srv/moved", "1"), res(t, "g", "/srv/h", "1"))
	if got := actions(p); got != "kv.d:delete kv.f:replace kv.g:replace" {
		t.Fatalf("plan %s", got)
	}
	if got := strings.Join(f.calls, ", "); got != "delete /srv/d/f, delete /srv/d, create /srv/moved, create /srv/h, delete /srv/g" {
		t.Fatalf("calls: %s", got)
	}
	st, err := f.engine.Store.Load()
	if err != nil {
		t.Fatal(err)
	}
	if len(st.Resources) != 2 || st.Resources["kv.f"].ID != "/srv/moved" || len(st.Deposed) != 0 {
		t.Fatalf("state: %+v, deposed %+v", st.Resources, st.Deposed)
	}
	if p := f.plan(res(t, "f", "/srv/moved", "1"), res(t, "g", "/srv/h", "1")); !p.Empty() || p.HasDrift() {
		t.Fatalf("not converged: %+v", p)
	}
}

// TestDeleteOrderReachesDeposedRecords: a record deposed by an interrupted
// replace, inside a directory leaving the config, is removed before the
// directory too, and its removal is announced in that order.
func TestDeleteOrderReachesDeposedRecords(t *testing.T) {
	f := newFixture(t)
	f.use(true, f.kv())
	f.apply(res(t, "d", "/srv/d", "1"), res(t, "f", "/srv/d/f", "1"))
	// An apply that stopped after deposing kv.f, before creating /srv/moved.
	st, err := f.engine.Store.Load()
	if err != nil {
		t.Fatal(err)
	}
	st.Deposed = append(st.Deposed, st.Resources["kv.f"])
	delete(st.Resources, "kv.f")
	if err := f.engine.Store.Save(st); err != nil {
		t.Fatal(err)
	}
	f.calls = nil
	p := f.apply(res(t, "f", "/srv/moved", "1"))
	if got := actions(p); got != "kv.f:delete kv.d:delete kv.f:create" {
		t.Fatalf("plan %s", got)
	}
	if got := strings.Join(f.calls, ", "); got != "delete /srv/d/f, delete /srv/d, create /srv/moved" {
		t.Fatalf("calls: %s", got)
	}
}

// TestDeleteOrderReachesReplacedDependents: a replaced record that depended
// on a record leaving the config is removed before it, as dependents are.
func TestDeleteOrderReachesReplacedDependents(t *testing.T) {
	f := newFixture(t)
	top := res(t, "top", "top", "1")
	top.DependsOn = []string{"kv.base"}
	f.apply(res(t, "base", "base", "1"), top)
	f.calls = nil
	f.apply(res(t, "top", "top2", "1"))
	if got := strings.Join(f.calls, ", "); got != "delete top, delete base, create top2" {
		t.Fatalf("calls: %s", got)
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

// TestPlanDifferencesInTheState: plans can differ only in what an apply would
// update in the state, as after one that failed in between.
func TestPlanDifferencesInTheState(t *testing.T) {
	got := planDifferences(&Plan{Unrecorded: []string{"kv.a", "kv.b"}}, &Plan{Unrecorded: []string{"kv.b"}, Forgotten: []string{"kv.c"}})
	want := []string{"record kv.a: in the approved plan, not any more", "forgotten kv.c: new"}
	if !slices.Equal(got, want) {
		t.Fatalf("got %q", got)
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
	if got := f.ownership("kv.new"); got != state.Adopted {
		t.Fatalf("the record did not keep its ownership: %s", got)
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
		s.TriggeredBy = triggers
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

// kvLast is the kv type, removing a record that leaves the config after
// the items.
type kvLast struct{ kvImpl }

func (kvLast) DeleteLast() {}

// TestDeleteLast: a record of a DeleteLast type that leaves the config is
// removed after the items, so a resource that used it lets go of it first,
// as a package that moves to another remote before the old remote goes;
// but one that a resource's triggered_by listed still goes before that
// resource, so the trigger reacts to its removal.
func TestDeleteLast(t *testing.T) {
	var order []string
	fixture := func() *fixture {
		f := newFixture(t)
		f.use(false, kvLast{f.kv()})
		f.engine.OnEvent = func(e Event) {
			if e.Kind == "start" {
				order = append(order, e.Address+":"+string(e.Action))
			}
		}
		return f
	}
	f := fixture()
	pkg := func(remote string) graph.Resource {
		r := res(t, "pkg", "pkg", "from "+remote)
		r.DependsOn = []string{"kv." + remote}
		return r
	}
	f.apply(res(t, "old", "old", "v"), pkg("old"))
	order = nil
	want := "kv.new:create kv.pkg:update kv.old:delete"
	if got := actions(f.apply(res(t, "new", "new", "v"), pkg("new"))); got != want {
		t.Fatalf("plan: %s", got)
	}
	if got := strings.Join(order, " "); got != want {
		t.Fatalf("order: %s", got)
	}
	if p := f.plan(res(t, "new", "new", "v"), pkg("new")); !p.Empty() || p.HasDrift() {
		t.Fatalf("not converged: %s", actions(p))
	}
	// Removal still goes in reverse: the package, then its remote.
	order = nil
	f.apply()
	if got := strings.Join(order, " "); got != "kv.pkg:delete kv.new:delete" {
		t.Fatalf("order: %s", got)
	}

	f = fixture()
	svc := func(triggers ...string) graph.Resource {
		s := res(t, "svc", "svc", "on")
		s.TriggeredBy = triggers
		return s
	}
	f.apply(res(t, "site", "site", "v"), svc("kv.site"))
	order = nil
	want = "kv.site:delete kv.svc:trigger"
	if got := actions(f.apply(svc())); got != want {
		t.Fatalf("plan: %s", got)
	}
	if got := strings.Join(order, " "); got != want || len(f.triggers) != 1 {
		t.Fatalf("order: %s, triggers %v", got, f.triggers)
	}
}

// TestDeleteLastHoldsWhatItDependsOn: what a DeleteLast record depends on,
// leaving the config with it, waits with it for the items, removed after
// it; when a trigger lists it, both go before that trigger's resource, so
// the trigger reacts to its removal.
func TestDeleteLastHoldsWhatItDependsOn(t *testing.T) {
	var order []string
	fixture := func() *fixture {
		f := newFixture(t)
		f.engine.Registry = resource.NewRegistry(
			resource.Define[kvSpec, kvObserved, kvData]("kv", "", false, kvLast{f.kv()}),
			resource.Define[kvSpec, kvObserved, kvData]("file", "", false, f.kv()))
		f.engine.OnEvent = func(e Event) {
			if e.Kind == "start" {
				order = append(order, e.Address+":"+string(e.Action))
			}
		}
		return f
	}
	marker, err := graph.New("file", "marker", kvSpec{Key: "marker", Value: "v"})
	if err != nil {
		t.Fatal(err)
	}
	old := res(t, "old", "old", "v")
	old.DependsOn = []string{"file.marker"}
	pkg := func(remote string) graph.Resource {
		r := res(t, "pkg", "pkg", "from "+remote)
		r.DependsOn = []string{"kv." + remote}
		return r
	}
	remote := res(t, "new", "new", "v")

	f := fixture()
	f.apply(marker, old, pkg("old"))
	order = nil
	want := "kv.new:create kv.pkg:update kv.old:delete file.marker:delete"
	if got := actions(f.apply(remote, pkg("new"))); got != want {
		t.Fatalf("plan: %s", got)
	}
	if got := strings.Join(order, " "); got != want {
		t.Fatalf("order: %s", got)
	}
	if p := f.plan(remote, pkg("new")); !p.Empty() || p.HasDrift() {
		t.Fatalf("not converged: %s", actions(p))
	}

	f = fixture()
	svc := func(triggers ...string) graph.Resource {
		s := res(t, "svc", "svc", "on")
		s.TriggeredBy = triggers
		return s
	}
	f.apply(marker, old, pkg("old"), svc("file.marker"))
	order = nil
	want = "kv.new:create kv.pkg:update kv.old:delete file.marker:delete kv.svc:trigger"
	if got := actions(f.apply(remote, pkg("new"), svc())); got != want {
		t.Fatalf("plan: %s", got)
	}
	if got := strings.Join(order, " "); got != want || len(f.triggers) != 1 {
		t.Fatalf("order: %s, triggers %v", got, f.triggers)
	}
}

func TestTriggerActionFiresTriggers(t *testing.T) {
	f := newFixture(t)
	mid := func() graph.Resource {
		m := res(t, "mid", "mid", "v")
		m.TriggeredBy = []string{"kv.src"}
		return m
	}
	top := func() graph.Resource {
		s := res(t, "top", "top", "v")
		s.TriggeredBy = []string{"kv.mid"}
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
		t.Fatalf("unit was not deleted: %v", f.host)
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

// kvFirst is the kv type, deleting before it replaces.
type kvFirst struct{ kvImpl }

func (kvFirst) DeleteBeforeReplace() {}

func TestReplaceDeletesFirst(t *testing.T) {
	f := newFixture(t)
	f.use(false, kvFirst{f.kv()})
	var events []string
	f.engine.OnEvent = func(e Event) {
		if e.Kind == "start" {
			events = append(events, e.Address+":"+string(e.Action))
		}
	}
	f.apply(res(t, "a", "k1", "v1"))
	f.calls, events = nil, nil
	p := f.apply(res(t, "a", "k2", "v1"))
	if got := actions(p); got != "kv.a:replace" || p.Changes[0].OldID != "k1" {
		t.Fatalf("plan: %s %+v", got, p.Changes)
	}
	if got := strings.Join(f.calls, ", "); got != "delete k1, create k2" {
		t.Fatalf("calls: %s", got)
	}
	if got := strings.Join(events, " "); got != "kv.a:delete kv.a:replace" {
		t.Fatalf("events: %s", got)
	}
	st, err := f.engine.Store.Load()
	if err != nil {
		t.Fatal(err)
	}
	if len(st.Resources) != 1 || st.Resources["kv.a"].ID != "k2" || len(st.Deposed) != 0 {
		t.Fatalf("state: %+v, deposed %+v", st.Resources, st.Deposed)
	}
	if _, ok := f.host["k1"]; ok || f.host["k2"] != "v1" {
		t.Fatalf("host: %v", f.host)
	}
	if p := f.plan(res(t, "a", "k2", "v1")); !p.Empty() || p.HasDrift() {
		t.Fatalf("not converged: %+v", p)
	}
}

// An apply that stops before it reaches a replacement that deletes first
// leaves the next one the same replacement: the old key still goes first.
func TestReplaceDeletesFirstAfterAStop(t *testing.T) {
	f := newFixture(t)
	f.use(false, kvFirst{f.kv()})
	f.apply(res(t, "a", "k1", "v1"))
	a := res(t, "a", "k2", "v1")
	a.DependsOn = []string{"kv.b"}
	rs := []graph.Resource{res(t, "b", "b", "v"), a}
	ctx, cancel := context.WithCancel(context.Background())
	f.engine.OnEvent = func(e Event) {
		if e.Kind == "done" {
			cancel()
		}
	}
	if _, err := f.engine.Apply(ctx, &graph.Graph{Resources: rs}, nil); err == nil {
		t.Fatal("the apply was not stopped")
	}
	f.engine.OnEvent = nil
	if f.host["b"] == "" || f.host["k1"] == "" {
		t.Fatalf("host: %v", f.host)
	}
	f.calls = nil
	if got := actions(f.apply(rs...)); got != "kv.a:replace" {
		t.Errorf("plan: %s", got)
	}
	if got := strings.Join(f.calls, ", "); got != "delete k1, create k2" {
		t.Errorf("calls: %s", got)
	}
	if p := f.plan(rs...); !p.Done() {
		t.Errorf("not converged: %s", actions(p))
	}
}

// kvLeft is the kv type with a Delete that leaves the key to the resources
// in the config, and a Create that fails for the value "bad".
type kvLeft struct{ kvFirst }

func (k kvLeft) Delete(c *resource.Ctx, s *kvSpec, d kvData) error {
	*k.calls = append(*k.calls, "leave "+s.Key)
	c.Left = c.Replacement != nil || len(c.Declared) > 0
	return nil
}

func (k kvLeft) Create(c *resource.Ctx, s *kvSpec, existing *kvObserved) (kvData, error) {
	if s.Value == "bad" {
		return kvData{}, errors.New("bad value")
	}
	return k.kvFirst.Create(c, s, existing)
}

// A record whose Delete leaves what it made to another resource stays until
// that one is made: a failed apply runs the Delete again next time.
func TestDeleteLeavesToAnother(t *testing.T) {
	for name, next := range map[string]string{"replaced": "a", "left the config": "b"} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			f.use(false, kvLeft{kvFirst{f.kv()}})
			ids := func() string {
				t.Helper()
				st, err := f.engine.Store.Load()
				if err != nil {
					t.Fatal(err)
				}
				var out []string
				for _, rec := range allRecords(st) {
					out = append(out, rec.Address+"="+rec.ID)
				}
				return strings.Join(out, " ")
			}
			f.apply(res(t, "a", "k1", "v1"))
			for range 2 {
				f.calls = nil
				if _, err := f.engine.Apply(context.Background(), &graph.Graph{Resources: []graph.Resource{res(t, next, "k2", "bad")}}, nil); err == nil || !strings.Contains(err.Error(), "bad value") {
					t.Fatalf("err %v", err)
				}
				if got := strings.Join(f.calls, ", "); got != "leave k1" || ids() != "kv.a=k1" {
					t.Fatalf("calls %s, records %s", got, ids())
				}
			}
			// The old config goes on with the record.
			if p := f.plan(res(t, "a", "k1", "v1")); !p.Empty() {
				t.Fatalf("old config: %s", actions(p))
			}
			f.calls = nil
			f.apply(res(t, next, "k2", "v2"))
			if got := strings.Join(f.calls, ", "); got != "leave k1, create k2" || ids() != "kv."+next+"=k2" {
				t.Fatalf("calls %s, records %s", got, ids())
			}
		})
	}
}

func TestReplaceDeletesFirstForget(t *testing.T) {
	f := newFixture(t)
	f.use(false, kvFirst{f.kv()})
	a := res(t, "a", "k1", "v1")
	a.Lifecycle.OnRemove = graph.OnRemoveForget
	f.apply(a)
	f.calls = nil
	b := res(t, "a", "k2", "v1")
	b.Lifecycle.OnRemove = graph.OnRemoveForget
	if got := actions(f.apply(b)); got != "kv.a:replace" {
		t.Fatalf("plan: %s", got)
	}
	if got := strings.Join(f.calls, ", "); got != "create k2" {
		t.Fatalf("calls: %s", got)
	}
	if f.host["k1"] != "v1" || f.host["k2"] != "v1" {
		t.Fatalf("host: %v", f.host)
	}
}

func TestReplaceCreatesFirstByDefault(t *testing.T) {
	f := newFixture(t)
	f.apply(res(t, "a", "k1", "v1"))
	f.calls = nil
	f.apply(res(t, "a", "k2", "v1"))
	if got := strings.Join(f.calls, ", "); got != "create k2, delete k1" {
		t.Fatalf("calls: %s", got)
	}
}

// Two delete-first resources that swap identities each go on with the
// record of the identity they take: the host is updated, not deleted and
// created again, and removal undoes each from that record. A chain, where a
// takes b's old key while b moves on to a new one, does the same, and a's
// own old record is deleted after the items.
func TestReplaceDeletesFirstSwap(t *testing.T) {
	f := newFixture(t)
	f.use(false, kvFirst{f.kv()})
	f.apply(res(t, "a", "k1", "va"), res(t, "b", "k2", "vb"))
	f.calls = nil
	swapped := []graph.Resource{res(t, "a", "k2", "va"), res(t, "b", "k1", "vb")}
	p := f.apply(swapped...)
	if got := actions(p); got != "kv.a:update kv.b:update" || p.Changes[0].MovedFrom != "kv.b" || p.Changes[1].MovedFrom != "kv.a" {
		t.Fatalf("plan: %s %+v", got, p.Changes)
	}
	if got := strings.Join(f.calls, ", "); got != "update k2, update k1" {
		t.Fatalf("calls: %s", got)
	}
	if f.host["k1"] != "vb" || f.host["k2"] != "va" {
		t.Fatalf("host: %v", f.host)
	}
	if p := f.plan(swapped...); !p.Empty() || p.HasDrift() {
		t.Fatalf("not converged: %+v", p)
	}
	f.calls = nil
	f.apply(res(t, "a", "k1", "va"), res(t, "b", "k3", "vb"))
	if got := strings.Join(f.calls, ", "); got != "update k1, create k3, delete k2" {
		t.Fatalf("calls: %s", got)
	}
	f.apply()
	if len(f.host) != 0 {
		t.Fatalf("host after removal: %v", f.host)
	}
}

// kvSecret is the kv type whose values starting with "secret" hide the
// path /s/<key>.
type kvSecret struct{ kvImpl }

func (kvSecret) SecretPaths(c *resource.Ctx, s *kvSpec) []string {
	if !strings.HasPrefix(s.Value, "secret") {
		return nil
	}
	return []string{"/s/" + s.Key}
}

// What a spec hid at the last apply stays hidden in the next plan: in the
// config, leaving it, replaced, or no longer hiding.
func TestSecretPaths(t *testing.T) {
	f := newFixture(t)
	k := f.kv()
	var seen []string
	k.onRead = func(c *resource.Ctx, s *kvSpec) {
		seen = seen[:0]
		for p := range c.Secret {
			seen = append(seen, p)
		}
		sort.Strings(seen)
	}
	f.use(false, kvSecret{k})
	f.apply(res(t, "a", "k1", "secret"), res(t, "b", "k2", "secret"), res(t, "c", "k3", "secret"), res(t, "d", "k4", "public"))
	// a stays hidden; b stops hiding; c is replaced by c's k5; d starts
	// hiding; e, which hid k6, leaves the config.
	f.plan(res(t, "a", "k1", "secret"), res(t, "b", "k2", "public"), res(t, "c", "k5", "public"), res(t, "d", "k4", "secret 2"))
	if got := strings.Join(seen, " "); got != "/s/k1 /s/k2 /s/k3 /s/k4" {
		t.Fatalf("secret: %s", got)
	}
	f.apply(res(t, "a", "k1", "secret"), res(t, "e", "k6", "secret"))
	f.plan(res(t, "a", "k1", "secret"))
	if got := strings.Join(seen, " "); got != "/s/k1 /s/k6" {
		t.Fatalf("secret, a record leaving: %s", got)
	}
	f.apply(res(t, "a", "k1", "public"))
	f.plan(res(t, "a", "k1", "public"))
	if got := strings.Join(seen, " "); got != "" {
		t.Fatalf("secret once nothing hides: %s", got)
	}
	// Types without SecretPaths hide nothing.
	if paths := resource.Define[kvSpec, kvObserved, kvData]("kv", "", false, f.kv()).SecretPaths(nil, &kvSpec{Key: "k", Value: "secret"}); paths != nil {
		t.Fatalf("paths %v", paths)
	}
}

func TestDuplicateID(t *testing.T) {
	f := newFixture(t)
	_, err := f.engine.Plan(context.Background(), &graph.Graph{Resources: []graph.Resource{res(t, "a", "k1", "v1"), res(t, "b", "k1", "v2")}})
	if err == nil || err.Error() != `kv.a and kv.b both manage kv "k1": keep one` {
		t.Fatalf("err = %v", err)
	}
	if f.reads != 0 {
		t.Fatalf("read %d times before failing", f.reads)
	}
	_, err = f.engine.Apply(context.Background(), &graph.Graph{Resources: []graph.Resource{res(t, "a", "k1", "v1"), res(t, "b", "k1", "v2")}}, nil)
	if err == nil || len(f.host) != 0 || len(f.calls) != 0 {
		t.Fatalf("applied: err %v, host %v, calls %v", err, f.host, f.calls)
	}
}

// kvPaths is the kv type keeping the path /x/<key>.
type kvPaths struct{ kvImpl }

func (kvPaths) ManagedPaths(c *resource.Ctx, s *kvSpec) ([]string, error) {
	if s.Key == "bad" {
		return nil, errors.New("no path")
	}
	return []string{"/x/" + s.Key}, nil
}

// managedSeen returns the sorted paths in c.Managed that Reads saw.
func managedSeen(impl *kvImpl) *[]string {
	var seen []string
	impl.onRead = func(c *resource.Ctx, s *kvSpec) {
		seen = seen[:0]
		for p := range c.Managed {
			seen = append(seen, p)
		}
		sort.Strings(seen)
	}
	return &seen
}

func TestManagedPaths(t *testing.T) {
	f := newFixture(t)
	k := f.kv()
	seen := managedSeen(&k)
	f.use(false, kvPaths{k})
	f.apply(res(t, "a", "k1", "v"), res(t, "b", "k2", "v"))
	f.plan(res(t, "a", "k1", "v"))
	if got := strings.Join(*seen, " "); got != "/x/k1" {
		t.Fatalf("managed: %s", got)
	}
	_, err := f.engine.Plan(context.Background(), &graph.Graph{Resources: []graph.Resource{res(t, "a", "k1", "v"), res(t, "c", "bad", "v")}})
	if err == nil || err.Error() != "kv.c: no path" {
		t.Fatalf("err = %v", err)
	}
	// Types without ManagedPaths keep nothing.
	if paths, err := resource.Define[kvSpec, kvObserved, kvData]("kv", "", false, f.kv()).ManagedPaths(nil, &kvSpec{Key: "k"}); paths != nil || err != nil {
		t.Fatalf("paths %v, err %v", paths, err)
	}
}

func TestLeavingPathRecords(t *testing.T) {
	f := newFixture(t)
	k := f.kv()
	seen := managedSeen(&k)
	f.use(true, k)
	forget := res(t, "forget", "/p/forget", "v")
	forget.Lifecycle.OnRemove = graph.OnRemoveForget
	stay := res(t, "stay", "/p/stay", "v")
	f.apply(stay, res(t, "owned", "/p/owned", "v"), forget)
	var leaving []string
	seeManaged := k.onRead
	k.onRead = func(c *resource.Ctx, s *kvSpec) {
		seeManaged(c, s)
		leaving = leaving[:0]
		for p := range c.Leaving {
			leaving = append(leaving, p)
		}
	}
	f.use(true, k)
	p := f.plan(stay)
	if got := strings.Join(*seen, " "); got != "/p/owned /p/stay" {
		t.Fatalf("managed: %s", got)
	}
	// Only a leaving record holds /p/owned: it keeps no directory above it.
	if got := strings.Join(leaving, " "); got != "/p/owned" {
		t.Fatalf("leaving: %s", got)
	}
	if got := actions(p); got != "kv.forget:forget kv.owned:delete" {
		t.Fatalf("plan: %s", got)
	}
}

// TestLeavingPaths: of the paths in c.Managed, Leaving holds those that
// only records leaving the config manage, not one a resource of the config
// takes over.
func TestLeavingPaths(t *testing.T) {
	f := newFixture(t)
	k := f.kv()
	var leaving []string
	k.onRead = func(c *resource.Ctx, s *kvSpec) {
		leaving = leaving[:0]
		for p := range c.Leaving {
			if !c.Managed[p] {
				t.Errorf("%s is leaving, not managed", p)
			}
			leaving = append(leaving, p)
		}
		sort.Strings(leaving)
	}
	f.use(true, k)
	stay := res(t, "stay", "/p/stay", "v")
	f.apply(stay, res(t, "owned", "/p/owned", "v"), res(t, "moved", "/p/moved", "v"))
	f.plan(stay, res(t, "renamed", "/p/moved", "v"))
	if got := strings.Join(leaving, " "); got != "/p/owned" {
		t.Fatalf("leaving: %s", got)
	}
}

// kvTree is the kv type whose value at a key is the list of host keys
// under it that no resource manages, as a purging directory observes its
// entries, and git_bare_repo the owners of what is in it.
type kvTree struct{ kvImpl }

func (k kvTree) Read(c *resource.Ctx, s *kvSpec) (kvObserved, bool, error) {
	o, ok, err := k.kvImpl.Read(c, s)
	if !ok || err != nil || s.Value != "" {
		return o, ok, err
	}
	var unmanaged []string
	for p := range k.host {
		if strings.HasPrefix(p, s.Key+"/") && !c.Managed[p] {
			unmanaged = append(unmanaged, p)
		}
	}
	sort.Strings(unmanaged)
	return kvObserved{Value: strings.Join(unmanaged, " ")}, true, nil
}

// TestDriftUnderTheLastManagedPaths: a path inside a tree whose record
// leaves the config and is forgotten is unmanaged now, so the tree updates;
// but the last apply managed it, so that is no change outside tend. A path
// that appears by hand still is.
func TestDriftUnderTheLastManagedPaths(t *testing.T) {
	f := newFixture(t)
	f.use(true, kvTree{f.kv()})
	tree := res(t, "tree", "/t", "")
	a := res(t, "a", "/t/a", "v")
	a.Lifecycle.OnRemove = graph.OnRemoveForget
	f.apply(tree, a)
	p := f.plan(tree)
	if got := actions(p); got != "kv.a:forget kv.tree:update" || p.HasDrift() {
		t.Fatalf("plan %s, drift %+v", got, p.Drift)
	}
	f.host["/t/b"] = "by hand"
	if p := f.plan(tree); len(p.Drift) != 1 || fmt.Sprint(p.Drift[0].Diff[0].New) != "/t/b" {
		t.Fatalf("drift %+v", p.Drift)
	}
}

// kvWhole is the kv type that lacks what is about to leave it: a path under
// its key that only a record leaving the config manages, as an archive
// lacks an entry whose file resource goes.
type kvWhole struct{ kvImpl }

func (kvWhole) Refills() {}

func (k kvWhole) Read(c *resource.Ctx, s *kvSpec) (kvObserved, bool, error) {
	o, ok, err := k.kvImpl.Read(c, s)
	for p := range c.Leaving {
		if strings.HasPrefix(p, s.Key+"/") {
			o.Value += " without " + p
		}
	}
	return o, ok, err
}

// TestLeavingPathComesBack: what a record leaving the config takes out of
// another resource, that resource puts back in the same apply. It is no
// change outside tend, and once the record is removed nothing is leaving.
func TestLeavingPathComesBack(t *testing.T) {
	f := newFixture(t)
	f.use(true, kvWhole{f.kv()})
	whole := res(t, "whole", "/w", "v")
	f.apply(whole, res(t, "a", "/w/a", "v"))
	if p := f.apply(whole); actions(p) != "kv.a:delete kv.whole:update" || p.HasDrift() {
		t.Fatalf("plan %s, drift %+v", actions(p), p.Drift)
	}
	if p := f.plan(whole); !p.Empty() || p.HasDrift() {
		t.Fatalf("not converged: %s, drift %+v", actions(p), p.Drift)
	}

	// A path that moves out goes before that resource is applied, not after
	// its replacement exists; elsewhere the old one goes last.
	f.apply(whole, res(t, "a", "/w/a", "v"), res(t, "b", "/b", "v"))
	f.calls = nil
	moved := []graph.Resource{whole, res(t, "a", "/a", "v"), res(t, "b", "/b2", "v")}
	if p := f.apply(moved...); actions(p) != "kv.whole:update kv.a:replace kv.b:replace" || p.HasDrift() {
		t.Fatalf("plan %s, drift %+v", actions(p), p.Drift)
	}
	if got := strings.Join(f.calls, ", "); got != "delete /w/a, update /w, create /a, create /b2, delete /b" {
		t.Fatalf("calls %s", got)
	}
	if p := f.plan(moved...); !p.Empty() || p.HasDrift() {
		t.Fatalf("not converged: %s, drift %+v", actions(p), p.Drift)
	}
}

// kvShared is the kv type that says when its Delete runs while another
// resource has its path.
type kvShared struct{ kvImpl }

func (k kvShared) Delete(c *resource.Ctx, s *kvSpec, d kvData) error {
	if c.Managed[s.Key] && !c.Leaving[s.Key] {
		*k.calls = append(*k.calls, "shared")
		return nil
	}
	return k.kvImpl.Delete(c, s, d)
}

// TestPathOfTwoTypes: a record that leaves a path which a resource in the
// config has too, as a directory does an archive's, is told so. One that
// gives way to a resource of another type there is not: nothing of that is
// on the host yet.
func TestPathOfTwoTypes(t *testing.T) {
	f := newFixture(t)
	f.engine.Registry = resource.NewRegistry(
		resource.Define[kvSpec, kvObserved, kvData]("dir", "", true, kvShared{f.kv()}),
		resource.Define[kvSpec, kvObserved, kvData]("kv", "", true, f.kv()))
	dir := func(key string) graph.Resource {
		r := res(t, "d", key, "v")
		r.Type = "dir"
		return r
	}
	a := res(t, "a", "/p", "v")
	deletes := func(want string, rs ...graph.Resource) {
		t.Helper()
		f.calls = nil
		f.apply(rs...)
		if got := strings.Join(f.calls, ", "); got != want {
			t.Fatalf("calls %q, want %q", got, want)
		}
		if p := f.plan(rs...); !p.Empty() || p.HasDrift() {
			t.Fatalf("not converged: %s, drift %+v", actions(p), p.Drift)
		}
	}
	f.apply(dir("/p"), a)
	deletes("shared", a)
	f.apply()
	f.apply(dir("/p"), a)
	deletes("create /q, shared", dir("/q"), a)
	f.apply()
	f.apply(dir("/p"))
	deletes("delete /p, create /p", a)
}

// kvKind is the kv type for one kind of thing at a path, as file and
// directory are: its Read fails on a value of another kind.
type kvKind struct {
	kvImpl
	kind string
}

func (k kvKind) Read(c *resource.Ctx, s *kvSpec) (kvObserved, bool, error) {
	if v, ok := k.host[s.Key]; ok && !strings.HasPrefix(v, k.kind+":") {
		return kvObserved{}, false, fmt.Errorf("%s exists but is not a %s", s.Key, k.kind)
	}
	return k.kvImpl.Read(c, s)
}

func TestPathChangesType(t *testing.T) {
	typed := func(typ, key, value string) graph.Resource {
		r, err := graph.New(typ, "x", kvSpec{Key: key, Value: value})
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	// file and dir read only their own kind; link, like symlink, takes
	// whatever is at the path.
	setup := func(host map[string]string, first graph.Resource) *fixture {
		f := newFixture(t)
		maps.Copy(f.host, host)
		f.engine.Registry = resource.NewRegistry(
			resource.Define[kvSpec, kvObserved, kvData]("file", "", true, kvKind{f.kv(), "file"}),
			resource.Define[kvSpec, kvObserved, kvData]("dir", "", true, kvKind{f.kv(), "dir"}),
			resource.Define[kvSpec, kvObserved, kvData]("link", "", true, f.kv()))
		f.apply(first)
		return f
	}
	file := typed("file", "/p/x", "file:a")

	// A created file is deleted first, so the directory is created on a
	// free path: what is there now, a file, is not read.
	f := setup(nil, file)
	dir := typed("dir", "/p/x", "dir:b")
	if got := actions(f.apply(dir)); got != "file.x:delete dir.x:create" {
		t.Fatalf("got %s", got)
	}
	if f.host["/p/x"] != "dir:b" {
		t.Fatalf("host %v", f.host)
	}
	if p := f.plan(dir); !p.Empty() || p.HasDrift() {
		t.Fatalf("not converged: %s", actions(p))
	}

	// One that is adopted needs a decision first. Deleted, it leaves the
	// path free.
	f = setup(map[string]string{"/p/x": "link:original"}, typed("link", "/p/x", "link:t"))
	p := f.plan(file)
	if got := actions(p); got != "link.x:undecided file.x:create" || len(p.Problems) != 1 || p.Problems[0].Address != "link.x" {
		t.Fatalf("got %s, problems %v", got, p.Problems)
	}
	g := &graph.Graph{Resources: []graph.Resource{file}, Removed: []graph.Removed{{From: "link.x", OnRemove: graph.OnRemoveDelete}}}
	if got := actions(f.applyGraph(g)); got != "link.x:delete file.x:create" {
		t.Fatalf("got %s", got)
	}
	if f.host["/p/x"] != "file:a" || f.ownership("file.x") != state.Owned {
		t.Fatalf("host %v, %s", f.host, f.ownership("file.x"))
	}

	// One that is forgotten is still there: a link takes it over, adopted;
	// a directory cannot.
	f = setup(nil, file)
	forget := []graph.Removed{{From: "file.x", OnRemove: graph.OnRemoveForget}}
	if _, err := f.engine.Plan(context.Background(), &graph.Graph{Resources: []graph.Resource{dir}, Removed: forget}); err == nil ||
		err.Error() != "dir.x: read: /p/x exists but is not a dir" {
		t.Fatalf("err = %v", err)
	}
	link := typed("link", "/p/x", "link:t")
	if got := actions(f.applyGraph(&graph.Graph{Resources: []graph.Resource{link}, Removed: forget})); got != "file.x:forget link.x:create(adopt)" {
		t.Fatalf("got %s", got)
	}
	if f.ownership("link.x") != state.Adopted {
		t.Fatalf("ownership %s", f.ownership("link.x"))
	}
}

// kvLeaves is the kv type whose Delete leaves something at the key, as an
// archive leaves the directory it was extracted into.
type kvLeaves struct{ kvImpl }

func (k kvLeaves) Delete(c *resource.Ctx, s *kvSpec, d kvData) error {
	k.host[s.Key] = "left"
	return nil
}

// What a record deleted first leaves at the path is not tend's: the
// resource that takes the path adopts it, though the plan cannot tell.
func TestWhatADeletedRecordLeavesIsAdopted(t *testing.T) {
	f := newFixture(t)
	f.engine.Registry = resource.NewRegistry(
		resource.Define[kvSpec, kvObserved, kvData]("kv", "", true, f.kv()),
		resource.Define[kvSpec, kvObserved, kvData]("leaves", "", true, kvLeaves{f.kv()}))
	old, err := graph.New("leaves", "a", kvSpec{Key: "/p", Value: "v"})
	if err != nil {
		t.Fatal(err)
	}
	f.apply(old)
	if got := actions(f.apply(res(t, "a", "/p", "v"))); got != "leaves.a:delete kv.a:create" {
		t.Fatalf("plan %s", got)
	}
	if got := f.ownership("kv.a"); got != state.Adopted {
		t.Fatalf("ownership %s", got)
	}
}

// kvFailing refuses to create the key "fail" and to delete the key "stuck".
type kvFailing struct{ kvImpl }

func (k kvFailing) Create(c *resource.Ctx, s *kvSpec, existing *kvObserved) (kvData, error) {
	if s.Key == "fail" {
		return kvData{}, errors.New("refused")
	}
	return k.kvImpl.Create(c, s, existing)
}

func (k kvFailing) Delete(c *resource.Ctx, s *kvSpec, d kvData) error {
	if s.Key == "stuck" {
		return errors.New("refused")
	}
	return k.kvImpl.Delete(c, s, d)
}

func TestRefreshedRecordSurvivesAFailure(t *testing.T) {
	for _, between := range []bool{true, false} {
		f := newFixture(t)
		f.use(false, kvFailing{f.kv()})
		f.apply(res(t, "a", "k1", "v"))
		// a takes on_remove = "forget", which changes nothing on the host;
		// b is created (or not), then c fails.
		a := res(t, "a", "k1", "v")
		a.Lifecycle.OnRemove = graph.OnRemoveForget
		rs := []graph.Resource{a}
		want := "kv.a:forget"
		if between {
			b := res(t, "b", "k2", "v")
			b.DependsOn = []string{"kv.a"}
			rs = append(rs, b)
			want = "kv.b:delete kv.a:forget"
		}
		c := res(t, "c", "fail", "v")
		c.DependsOn = []string{"kv.a"}
		rs = append(rs, c)
		if _, err := f.engine.Apply(context.Background(), &graph.Graph{Resources: rs}, nil); err == nil || err.Error() != "kv.c: refused" {
			t.Fatalf("err = %v", err)
		}
		// The record of a keeps its lifecycle: removing it forgets it.
		if got := actions(f.plan()); got != want {
			t.Fatalf("between %v: removal plan %s, want %s", between, got, want)
		}
	}
}

// TestLifecycleSurvivesAnEarlierFailure: a lifecycle the config sets holds
// even when an apply fails before it reaches the resource, in an earlier one
// or in the resource's own change, and when the resource is being replaced.
func TestLifecycleSurvivesAnEarlierFailure(t *testing.T) {
	forget := graph.Lifecycle{OnRemove: graph.OnRemoveForget}
	fail := res(t, "c", "fail", "v")
	for _, tc := range []struct {
		name string
		lc   graph.Lifecycle
		rs   func(lc graph.Lifecycle) []graph.Resource
		want string // the plan once kv.a leaves the config, or its error
	}{
		{"an earlier resource", forget, func(lc graph.Lifecycle) []graph.Resource {
			a := res(t, "a", "k1", "v")
			a.DependsOn, a.Lifecycle = []string{"kv.c"}, lc
			return []graph.Resource{fail, a}
		}, "kv.a:forget"},
		{"prevent_destroy", graph.Lifecycle{PreventDestroy: true}, func(lc graph.Lifecycle) []graph.Resource {
			a := res(t, "a", "k1", "v")
			a.DependsOn, a.Lifecycle = []string{"kv.c"}, lc
			return []graph.Resource{fail, a}
		}, "kv.a: removed from config, but it has prevent_destroy"},
		// k1 is still there: replacing it failed.
		{"its own replace", forget, func(lc graph.Lifecycle) []graph.Resource {
			a := res(t, "a", "fail", "v")
			a.Lifecycle = lc
			return []graph.Resource{a}
		}, "kv.a:forget"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			f.use(false, kvFailing{f.kv()})
			f.apply(res(t, "a", "k1", "v"))
			if _, err := f.engine.Apply(context.Background(), graphOf(tc.rs(tc.lc)...), nil); err == nil || !strings.HasSuffix(err.Error(), ": refused") {
				t.Fatalf("err = %v", err)
			}
			p, err := f.engine.Plan(context.Background(), graphOf())
			if err != nil && err.Error() != tc.want || err == nil && actions(p) != tc.want {
				t.Fatalf("removal plan %s, %v, want %s", actions(p), err, tc.want)
			}
		})
	}

	// A removed block decides too, when another removal fails before it.
	for _, tc := range []struct{ was, removed, want string }{
		{"", graph.OnRemoveForget, "kv.b:delete kv.a:forget"},
		{graph.OnRemoveForget, graph.OnRemoveDelete, "kv.b:delete kv.a:delete"},
		{graph.OnRemoveForget, "", "kv.b:delete kv.a:forget"},
	} {
		f := newFixture(t)
		f.use(false, kvFailing{f.kv()})
		a := res(t, "a", "k1", "v")
		a.Lifecycle.OnRemove = tc.was
		f.apply(a, res(t, "b", "stuck", "v"))
		g := graphOf()
		if tc.removed != "" {
			g.Removed = []graph.Removed{{From: "kv.a", OnRemove: tc.removed}}
		}
		if _, err := f.engine.Apply(context.Background(), g, nil); err == nil || !strings.HasSuffix(err.Error(), ": refused") {
			t.Fatalf("err = %v", err)
		}
		if got := actions(f.plan()); got != tc.want {
			t.Fatalf("%+v: plan %s", tc, got)
		}
	}

	// A prevent_destroy set together with a new identity is about the new
	// resource: the plan that deletes the old one was approved, and goes on.
	f := newFixture(t)
	f.use(false, kvFailing{f.kv()})
	f.apply(res(t, "a", "k1", "v"))
	a := res(t, "a", "fail", "v")
	a.Lifecycle.PreventDestroy = true
	if _, err := f.engine.Apply(context.Background(), graphOf(a), nil); err == nil {
		t.Fatal("apply did not fail")
	}
	if got := actions(f.plan(a)); got != "kv.a:create kv.a:delete" {
		t.Fatalf("plan %s", got)
	}
}

func TestReplacedIdentityIsTakenOver(t *testing.T) {
	// a moves from k1 to k2 while b takes k1: b goes on with the record of
	// k1, which it says to forget.
	f := newFixture(t)
	f.host["k1"] = "original"
	f.apply(res(t, "a", "k1", "v1"))
	f.calls = nil
	a, b := res(t, "a", "k2", "v1"), res(t, "b", "k1", "v2")
	b.Lifecycle.OnRemove = graph.OnRemoveForget
	p := f.apply(a, b)
	if got := actions(p); got != "kv.a:create kv.b:update" || p.Changes[1].MovedFrom != "kv.a" {
		t.Fatalf("plan: %s %+v", got, p.Changes)
	}
	if got := strings.Join(f.calls, ", "); got != "create k2, update k1" {
		t.Fatalf("calls: %s", got)
	}
	if p := f.plan(a, b); !p.Empty() || p.HasDrift() {
		t.Fatalf("not converged: %s %+v", actions(p), p.Drift)
	}
	f.apply()
	if !reflect.DeepEqual(f.host, map[string]string{"k1": "v2"}) {
		t.Fatalf("host after removal: %v", f.host)
	}

	// A chain: a moves from k1 to k2, which c leaves for k3. a goes on with
	// the record of k2, its own old record is deleted after the items, and
	// c is created.
	f = newFixture(t)
	f.apply(res(t, "a", "k1", "v"), res(t, "c", "k2", "v"))
	f.calls = nil
	a, c := res(t, "a", "k2", "v"), res(t, "c", "k3", "v")
	p = f.apply(a, c)
	if got := actions(p); got != "kv.a:move kv.c:create kv.a:delete" {
		t.Fatalf("plan: %s", got)
	}
	if got := strings.Join(f.calls, ", "); got != "create k3, delete k1" {
		t.Fatalf("calls: %s", got)
	}
	if !reflect.DeepEqual(f.host, map[string]string{"k2": "v", "k3": "v"}) {
		t.Fatalf("host: %v", f.host)
	}
	if p := f.plan(a, c); !p.Empty() || p.HasDrift() {
		t.Fatalf("not converged: %s %+v", actions(p), p.Drift)
	}

	// A record deposed by an interrupted replace from k1 to k2, whose
	// identity the config has again: a goes on with it, and the record of
	// k2 is deleted.
	f = newFixture(t)
	f.apply(res(t, "a", "k1", "v"))
	f.host["k2"] = "v"
	st, err := f.engine.Store.Load()
	if err != nil {
		t.Fatal(err)
	}
	old := st.Resources["kv.a"]
	k2 := *old
	k2.ID, k2.Spec = "k2", json.RawMessage(`{"key":"k2","value":"v"}`)
	st.Resources["kv.a"], st.Deposed = &k2, []*state.Record{old}
	if err := f.engine.Store.Save(st); err != nil {
		t.Fatal(err)
	}
	f.calls = nil
	if got := actions(f.apply(res(t, "a", "k1", "v"))); got != "kv.a:delete" {
		t.Fatalf("plan: %s", got)
	}
	if got := strings.Join(f.calls, ", "); got != "delete k2" {
		t.Fatalf("calls: %s", got)
	}
	if st, err = f.engine.Store.Load(); err != nil || st.Resources["kv.a"].ID != "k1" || len(st.Deposed) != 0 {
		t.Fatalf("state: %+v, deposed %+v, %v", st.Resources, st.Deposed, err)
	}
}

func TestReplacedPathRecords(t *testing.T) {
	f := newFixture(t)
	k := f.kv()
	seen := managedSeen(&k)
	var leaving []string
	seeManaged := k.onRead
	k.onRead = func(c *resource.Ctx, s *kvSpec) {
		seeManaged(c, s)
		leaving = slices.Sorted(maps.Keys(c.Leaving))
	}
	f.use(true, k)
	kept := func(key string) graph.Resource {
		r := res(t, "kept", key, "v")
		r.Lifecycle.OnRemove = graph.OnRemoveForget
		return r
	}
	f.apply(kept("/p/kept"), res(t, "owned", "/p/owned", "v"))
	f.calls = nil
	rs := []graph.Resource{kept("/p/kept2"), res(t, "owned", "/p/owned2", "v")}
	// A replaced path that its removal deletes is left to the record, as a
	// leaving one is; one that is forgotten is not managed.
	p := f.plan(rs...)
	if got := strings.Join(*seen, " "); got != "/p/kept2 /p/owned /p/owned2" {
		t.Fatalf("managed: %s", got)
	}
	if got := strings.Join(leaving, " "); got != "/p/owned" {
		t.Fatalf("leaving: %s", got)
	}
	if got := actions(p); got != "kv.kept:replace kv.owned:replace" || p.Changes[0].OldAction != Forget || p.Changes[1].OldAction != Delete {
		t.Fatalf("plan: %s %+v", got, p.Changes)
	}
	f.apply(rs...)
	if got := strings.Join(f.calls, ", "); got != "create /p/kept2, create /p/owned2, delete /p/owned" {
		t.Fatalf("calls: %s", got)
	}
	if !reflect.DeepEqual(f.host, map[string]string{"/p/kept": "v", "/p/kept2": "v", "/p/owned2": "v"}) {
		t.Fatalf("host: %v", f.host)
	}
}

// kvBlind is the kv type that notes in its data what it found, and cannot
// see a key right after creating it: Read fails, or finds nothing, once.
type kvBlind struct {
	kvImpl
	blind  *string // the key just created
	absent bool    // Read finds nothing rather than failing
}

func (k kvBlind) Read(c *resource.Ctx, s *kvSpec) (kvObserved, bool, error) {
	if *k.blind == s.Key {
		*k.blind = ""
		if k.absent {
			return kvObserved{}, false, nil
		}
		return kvObserved{}, false, errors.New("cannot see it")
	}
	return k.kvImpl.Read(c, s)
}

func (k kvBlind) Create(c *resource.Ctx, s *kvSpec, existing *kvObserved) (string, error) {
	found := "nothing"
	if existing != nil {
		found = existing.Value
	}
	_, err := k.kvImpl.Create(c, s, existing)
	*k.blind = s.Key
	return "found " + found, err
}

func (k kvBlind) Update(c *resource.Ctx, s *kvSpec, current kvObserved, d string) error {
	return k.kvImpl.Update(c, s, current, kvData{})
}

func (k kvBlind) Delete(c *resource.Ctx, s *kvSpec, d string) error {
	*k.calls = append(*k.calls, d)
	return k.kvImpl.Delete(c, s, kvData{})
}

// TestCreatedIsRecordedUnread: what an apply created or adopted is recorded
// with its ownership and data even when it cannot be read back, which fails
// the apply. The next plan does not take tend's own work for what was there
// before, nor the other way round, and removal gets the data.
func TestCreatedIsRecordedUnread(t *testing.T) {
	for _, absent := range []bool{false, true} {
		for _, original := range []string{"", "original"} {
			t.Run(fmt.Sprintf("absent %v, original %q", absent, original), func(t *testing.T) {
				f := newFixture(t)
				var blind string
				f.engine.Registry = resource.NewRegistry(resource.Define[kvSpec, kvObserved, string]("kv", "", false, kvBlind{f.kv(), &blind, absent}))
				own, data := state.Owned, "found nothing"
				if original != "" {
					f.host["k1"], own, data = original, state.Adopted, "found "+original
				}
				a := res(t, "a", "k1", "v")
				a.Lifecycle.OnRemove = graph.OnRemoveDelete
				_, err := f.engine.Apply(context.Background(), graphOf(a), nil)
				want := "kv.a: read after apply: cannot see it"
				if absent {
					want = "kv.a: k1 does not exist after apply"
				}
				if err == nil || err.Error() != want {
					t.Fatalf("err = %v", err)
				}
				if got := f.ownership("kv.a"); got != own {
					t.Fatalf("ownership %s, want %s", got, own)
				}
				if p := f.apply(a); !p.Empty() || p.HasDrift() {
					t.Fatalf("not converged: %s, drift %+v", actions(p), p.Drift)
				}
				f.calls = nil
				f.apply()
				if got := strings.Join(f.calls, ", "); got != data+", delete k1" {
					t.Fatalf("calls %s", got)
				}
			})
		}
	}

	// What really is not there is created again.
	f := newFixture(t)
	var blind string
	f.engine.Registry = resource.NewRegistry(resource.Define[kvSpec, kvObserved, string]("kv", "", false, kvBlind{f.kv(), &blind, true}))
	a := res(t, "a", "k1", "v")
	if _, err := f.engine.Apply(context.Background(), graphOf(a), nil); err == nil {
		t.Fatal("apply did not fail")
	}
	delete(f.host, "k1")
	if p := f.plan(a); actions(p) != "kv.a:create" || len(p.Drift) != 1 || !p.Drift[0].Gone {
		t.Fatalf("plan %s, drift %+v", actions(p), p.Drift)
	}
}

// kvBox is the kv type of things with others in them, as an environment has
// packages: an update of key empties it, taking along every key under key/.
type kvBox struct{ kvImpl }

func (k kvBox) Update(c *resource.Ctx, s *kvSpec, current kvObserved, d kvData) error {
	maps.DeleteFunc(k.host, func(key, _ string) bool { return strings.HasPrefix(key, s.Key+"/") })
	return k.kvImpl.Update(c, s, current, d)
}

// TestUpdateOfWhatTheApplyTookAway: a resource that the plan updates and that
// a change of what it depends on took away meanwhile is created, and tend's
// own from then on, as one found missing is. When nothing it depends on
// changed, someone else took it away: the apply fails.
func TestUpdateOfWhatTheApplyTookAway(t *testing.T) {
	r := func(name, key, value string, deps ...string) graph.Resource {
		r := res(t, name, key, value)
		r.DependsOn = deps
		return r
	}
	triggered := func(r graph.Resource, by ...string) graph.Resource {
		r.TriggeredBy = by
		return r
	}
	venv := func(value string) graph.Resource { return r("venv", "venv", value) }
	const pkg = "venv/pkg"
	for _, tc := range []struct {
		name          string
		before, after []graph.Resource
		calls, err    string
	}{
		{"it depends on that",
			[]graph.Resource{venv("1"), r("pkg", pkg, "1", "kv.venv")},
			[]graph.Resource{venv("2"), r("pkg", pkg, "2", "kv.venv")},
			"update venv, create venv/pkg", ""},
		{"it lists that in triggered_by",
			[]graph.Resource{venv("1"), triggered(r("pkg", pkg, "1"), "kv.venv")},
			[]graph.Resource{venv("2"), triggered(r("pkg", pkg, "2"), "kv.venv")},
			"update venv, create venv/pkg", ""},
		{"it depends on that through another",
			[]graph.Resource{venv("1"), r("pip", "pip", "1", "kv.venv"), r("pkg", pkg, "1", "kv.pip")},
			[]graph.Resource{venv("2"), r("pip", "pip", "1", "kv.venv"), r("pkg", pkg, "2", "kv.pip")},
			"update venv, create venv/pkg", ""},
		{"it depended on that until now",
			[]graph.Resource{venv("1"), r("pkg", pkg, "1", "kv.venv")},
			[]graph.Resource{venv("2"), r("pkg", pkg, "2")},
			"update venv, create venv/pkg", ""},
		{"another, that it depends on, did until now",
			[]graph.Resource{venv("1"), r("pip", "pip", "1", "kv.venv"), r("pkg", pkg, "1", "kv.pip")},
			[]graph.Resource{venv("2"), r("pip", "pip", "1"), r("pkg", pkg, "2", "kv.pip")},
			"update venv, create venv/pkg", ""},
		{"it does not depend on that",
			[]graph.Resource{venv("1"), r("other", "other", "1"), r("pkg", pkg, "1", "kv.other")},
			[]graph.Resource{venv("2"), r("other", "other", "1"), r("pkg", pkg, "2", "kv.other")},
			"update venv", "kv.pkg: kv venv/pkg disappeared during apply"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			f.use(false, kvBox{f.kv()})
			f.host[pkg] = "by hand"
			f.apply(tc.before...)
			if own := f.ownership("kv.pkg"); own != state.Adopted {
				t.Fatalf("ownership %s", own)
			}
			before, err := f.engine.Store.Load()
			if err != nil {
				t.Fatal(err)
			}
			f.calls, f.triggers = nil, nil
			p, err := f.engine.Apply(context.Background(), graphOf(tc.after...), nil)
			if fmt.Sprint(err) != cmp.Or(tc.err, "<nil>") {
				t.Fatalf("err = %v", err)
			}
			if got := actions(p); got != "kv.venv:update kv.pkg:update" {
				t.Fatalf("plan %s", got)
			}
			if got := strings.Join(f.calls, ", "); got != tc.calls || len(f.triggers) != 0 {
				t.Fatalf("calls %s, triggers %v", got, f.triggers)
			}
			if tc.err != "" {
				// The next apply finds it missing.
				if got := actions(f.apply(tc.after...)); got != "kv.pkg:create" {
					t.Fatalf("next plan %s", got)
				}
			}
			after, err := f.engine.Store.Load()
			if err != nil {
				t.Fatal(err)
			}
			if a, b := after.Resources["kv.pkg"], before.Resources["kv.pkg"]; a.Ownership != state.Owned || a.Serial != b.Serial {
				t.Fatalf("%s, number %d, was %d", a.Ownership, a.Serial, b.Serial)
			}
			if p := f.plan(tc.after...); !p.Done() || p.HasDrift() {
				t.Fatalf("not converged: %s, drift %+v", actions(p), p.Drift)
			}
		})
	}
}

// kvUnmarks is kvMark whose update of key takes the mark away from everything
// under key/, as loading a crontab from a file does.
type kvUnmarks struct{ kvMark }

func (k kvUnmarks) Update(c *resource.Ctx, s *kvSpec, current kvObserved, d kvData) error {
	for key, v := range maps.Clone(k.host) {
		if strings.HasPrefix(key, s.Key+"/") {
			delete(k.host, key)
			k.host["?"+key] = v
		}
	}
	return k.kvMark.Update(c, s, current, d)
}

// TestUpdateOfWhatTheApplyUnmarked: one that needs an import to be taken over
// is not made again in the place of its update, since what is there now may be
// the same thing: the apply fails, and the next plan asks.
func TestUpdateOfWhatTheApplyUnmarked(t *testing.T) {
	f := newFixture(t)
	f.use(false, kvUnmarks{kvMark{f.kv()}})
	config := func(value string) []graph.Resource {
		job := res(t, "job", "tab/job", value)
		job.DependsOn = []string{"kv.tab"}
		return []graph.Resource{res(t, "tab", "tab", value), job}
	}
	f.apply(config("1")...)
	f.calls = nil
	_, err := f.engine.Apply(context.Background(), graphOf(config("2")...), nil)
	if fmt.Sprint(err) != "kv.job: kv tab/job disappeared during apply" || strings.Join(f.calls, ", ") != "update tab" {
		t.Fatalf("err %v, calls %v", err, f.calls)
	}
	if p := f.plan(config("2")...); len(p.Problems) != 1 || !strings.Contains(p.Problems[0].Message, "to = kv.job") {
		t.Fatalf("next plan %s, problems %+v", actions(p), p.Problems)
	}
}

// kvBoxStops is kvBox whose Create of venv/pkg ends as after says: it refuses
// ("refused"), the run is stopped once it is made ("stopped") or it cannot be
// read back ("unread").
type kvBoxStops struct {
	kvBox
	after  *string
	cancel func()
	unread *bool
}

func (k kvBoxStops) Create(c *resource.Ctx, s *kvSpec, existing *kvObserved) (kvData, error) {
	after := *k.after
	*k.after = ""
	switch after {
	case "refused":
		return kvData{}, errors.New("refused")
	case "stopped":
		k.cancel()
	case "unread":
		*k.unread = true
	}
	return k.kvImpl.Create(c, s, existing)
}

func (k kvBoxStops) Read(c *resource.Ctx, s *kvSpec) (kvObserved, bool, error) {
	if *k.unread {
		*k.unread = false
		return kvObserved{}, false, errors.New("cannot see it")
	}
	return k.kvImpl.Read(c, s)
}

// TestStopAfterWhatTheApplyTookAway: a resource made again in the place of its
// update is recorded as tend's own also when the run ends right after, and one
// that could not be made is made by the next apply.
func TestStopAfterWhatTheApplyTookAway(t *testing.T) {
	config := func(value string) []graph.Resource {
		pkg, last := res(t, "pkg", "venv/pkg", value), res(t, "last", "last", value)
		pkg.DependsOn, last.DependsOn = []string{"kv.venv"}, []string{"kv.pkg"}
		return []graph.Resource{res(t, "venv", "venv", value), pkg, last}
	}
	for _, tc := range []struct{ after, err, next string }{
		{"refused", "kv.pkg: refused", "kv.pkg:create kv.last:update"},
		{"stopped", "context canceled: stopped before kv.last; what came before it is done and recorded", "kv.last:update"},
		{"unread", "kv.pkg: read after apply: cannot see it", "kv.last:update"},
	} {
		t.Run(tc.after, func(t *testing.T) {
			f := newFixture(t)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			after, unread := "", false
			f.use(false, kvBoxStops{kvBox{f.kv()}, &after, cancel, &unread})
			f.host["venv/pkg"] = "by hand"
			f.apply(config("1")...)
			after = tc.after
			if _, err := f.engine.Apply(ctx, graphOf(config("2")...), nil); err == nil || err.Error() != tc.err {
				t.Fatalf("err = %v", err)
			}
			if own := f.ownership("kv.pkg"); tc.after != "refused" && own != state.Owned {
				t.Fatalf("ownership %s", own)
			}
			if p := f.apply(config("2")...); actions(p) != tc.next || p.HasDrift() != (tc.after == "refused") {
				t.Fatalf("next plan %s, drift %+v", actions(p), p.Drift)
			}
			if own := f.ownership("kv.pkg"); own != state.Owned {
				t.Fatalf("ownership %s", own)
			}
			if p := f.plan(config("2")...); !p.Done() || p.HasDrift() {
				t.Fatalf("not converged: %s, drift %+v", actions(p), p.Drift)
			}
		})
	}
}

// kvWatch calls onCreate before each Create.
type kvWatch struct {
	kvImpl
	onCreate func(s *kvSpec)
}

func (k kvWatch) Create(c *resource.Ctx, s *kvSpec, existing *kvObserved) (kvData, error) {
	k.onCreate(s)
	return k.kvImpl.Create(c, s, existing)
}

func TestApplyCommitsEachResource(t *testing.T) {
	f := newFixture(t)
	statePath := filepath.Join(f.engine.Store.Dir, "state.json")
	var seen []string
	f.use(false, kvWatch{f.kv(), func(s *kvSpec) {
		// What came before is saved, and the whole state was not written
		// for it: a save costs what changed.
		st, err := f.engine.Store.Load()
		if err != nil {
			t.Fatal(err)
		}
		saved := slices.Sorted(maps.Keys(st.Resources))
		_, err = os.Stat(statePath)
		seen = append(seen, fmt.Sprintf("%s: [%s] %v", s.Key, strings.Join(saved, " "), os.IsNotExist(err)))
	}})
	f.apply(res(t, "a", "k1", "v"), res(t, "b", "k2", "v"), res(t, "c", "k3", "v"))
	if got := strings.Join(seen, ", "); got != "k1: [] true, k2: [kv.a] true, k3: [kv.a kv.b] true" {
		t.Fatalf("got %s", got)
	}
	// After the apply, state.json holds it all, and the journal is gone.
	if _, err := os.Stat(filepath.Join(f.engine.Store.Dir, "state.journal")); !os.IsNotExist(err) {
		t.Fatalf("journal: %v", err)
	}
	raw, err := os.ReadFile(statePath)
	if err != nil || !strings.Contains(string(raw), `"kv.c"`) {
		t.Fatalf("state.json: %v", err)
	}
	// An apply that changes no record commits nothing: the save at the end
	// is its one write.
	serial := func() int {
		st, err := f.engine.Store.Load()
		if err != nil {
			t.Fatal(err)
		}
		return st.Serial
	}
	before := serial()
	f.apply(res(t, "a", "k1", "v"), res(t, "b", "k2", "v"), res(t, "c", "k3", "v"))
	if got := serial() - before; got != 1 {
		t.Fatalf("an apply without changes wrote %d times", got)
	}
}

func TestDataDir(t *testing.T) {
	f := newFixture(t)
	k := f.kv()
	var dirs []string
	k.onRead = func(c *resource.Ctx, s *kvSpec) { dirs = append(dirs, c.DataDir) }
	f.use(false, k)
	f.plan(res(t, "a", "k1", "v"))
	f.apply(res(t, "a", "k1", "v"))
	want := filepath.Join(f.engine.Store.Dir, "data")
	if len(dirs) < 2 {
		t.Fatalf("reads: %v", dirs)
	}
	for _, d := range dirs {
		if d != want {
			t.Fatalf("DataDir %q, want %q", d, want)
		}
	}
}

// attrRes builds a kv resource that manages attributes; nil leaves them
// unmanaged.
func attrRes(t *testing.T, value string, attrs []string) graph.Resource {
	r, err := graph.New("kv", "a", kvSpec{Key: "k1", Value: value, Attributes: attrs})
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// diffs summarizes field diffs as "attr old -> new" entries.
func diffs(d []FieldDiff) string {
	var out []string
	for _, x := range d {
		out = append(out, fmt.Sprintf("%s %v -> %v", x.Attr, x.Old, x.New))
	}
	return strings.Join(out, ", ")
}

func TestDriftUnderTheStoredSpec(t *testing.T) {
	f := newFixture(t)
	f.attrs["k1"] = []string{"x"}
	if got := actions(f.apply(attrRes(t, "v1", nil))); got != "kv.a:create" {
		t.Fatalf("create: %s", got)
	}
	if p := f.plan(attrRes(t, "v1", nil)); !p.Empty() || p.HasDrift() {
		t.Fatalf("not converged: %+v", p)
	}

	// Starting to manage attributes: an update on them, no drift.
	p := f.apply(attrRes(t, "v1", []string{"y"}))
	if got := actions(p); got != "kv.a:update" || diffs(p.Changes[0].Diff) != "attributes [x] -> [y]" || p.HasDrift() {
		t.Fatalf("start managing: %s %s, drift %+v", got, diffs(p.Changes[0].Diff), p.Drift)
	}

	// Stopping: nothing to do, no drift; the host keeps its attributes.
	p = f.apply(attrRes(t, "v1", nil))
	if !p.Empty() || p.HasDrift() {
		t.Fatalf("stop managing: %+v", p)
	}
	if !reflect.DeepEqual(f.attrs["k1"], []string{"y"}) {
		t.Fatalf("attrs: %v", f.attrs)
	}

	// Managing them again, at the value they have.
	if p := f.apply(attrRes(t, "v1", []string{"y"})); !p.Empty() || p.HasDrift() {
		t.Fatalf("manage again: %+v", p)
	}

	// A change by hand is drift under a changed spec too.
	f.attrs["k1"] = []string{"z"}
	p = f.plan(attrRes(t, "v2", []string{"y"}))
	if len(p.Drift) != 1 || diffs(p.Drift[0].Diff) != "attributes [y] -> [z]" {
		t.Fatalf("drift: %+v", p.Drift)
	}
	if got := diffs(p.Changes[0].Diff); got != "attributes [z] -> [y], value v1 -> v2" {
		t.Fatalf("update: %s", got)
	}
	f.apply(attrRes(t, "v2", []string{"y"}))

	// One the new spec stops managing is drift, told once: nothing puts it
	// back, and the apply settles it.
	f.attrs["k1"] = []string{"z"}
	p = f.apply(attrRes(t, "v2", nil))
	if len(p.Drift) != 1 || diffs(p.Drift[0].Diff) != "attributes [y] -> [z]" || !p.Empty() {
		t.Fatalf("stop managing after a change by hand: %+v", p)
	}
	if p := f.plan(attrRes(t, "v2", nil)); !p.Empty() || p.HasDrift() || !reflect.DeepEqual(f.attrs["k1"], []string{"z"}) {
		t.Fatalf("not settled: %+v, attrs %v", p, f.attrs)
	}
	f.apply(attrRes(t, "v2", []string{"y"}))

	// A stored spec that no longer decodes, or cannot be read: the drift is
	// read under the new spec, as before.
	setStoredSpec := func(spec string) {
		st, err := f.engine.Store.Load()
		if err != nil {
			t.Fatal(err)
		}
		st.Resources["kv.a"].Spec = json.RawMessage(spec)
		if err := f.engine.Store.Save(st); err != nil {
			t.Fatal(err)
		}
	}
	for _, spec := range []string{`{"key":"k1","value":"v2","gone":1}`, `{"key":"k1","value":"unreadable","attributes":["y"]}`} {
		setStoredSpec(spec)
		p = f.plan(attrRes(t, "v2", nil))
		if len(p.Drift) != 1 || diffs(p.Drift[0].Diff) != "attributes [y] -> <nil>" || !p.Empty() {
			t.Fatalf("stored spec %s: drift %+v, changes %s", spec, p.Drift, actions(p))
		}
	}

	// An unchanged spec is read once per plan.
	f.apply(attrRes(t, "v2", []string{"y"}))
	f.reads = 0
	f.plan(attrRes(t, "v2", []string{"y"}))
	if f.reads != 1 {
		t.Fatalf("read %d times", f.reads)
	}
}

// lineSpec is a fake type with absent and sensitive, as file_line has: the
// key holds value, or, with absent, does not exist; sensitive shows only the
// value's digest.
type lineSpec struct {
	Key       string `json:"key"`
	Value     string `json:"value,omitempty"`
	Absent    bool   `json:"absent,omitempty"`
	Sensitive bool   `json:"sensitive,omitempty"`
}

type lineObserved struct {
	Value string `json:"value"`
}

type lineImpl struct {
	host  map[string]string
	calls *[]string
}

func (s *lineSpec) shown(v string) string {
	if s.Sensitive && v != "" {
		return fmt.Sprintf("digest(%s)", strings.ToUpper(v))
	}
	return v
}

func (lineImpl) Systems() []string { return everySystem }

func (l lineImpl) ID(s *lineSpec) string { return s.Key }

// Read: with absent, the resource always exists; without, it exists when
// the key does.
func (l lineImpl) Read(c *resource.Ctx, s *lineSpec) (lineObserved, bool, error) {
	v, ok := l.host[s.Key]
	return lineObserved{Value: s.shown(v)}, ok || s.Absent, nil
}

func (l lineImpl) Desired(c *resource.Ctx, s *lineSpec) (lineObserved, error) {
	if s.Absent {
		return lineObserved{}, nil
	}
	return lineObserved{Value: s.shown(s.Value)}, nil
}

func (l lineImpl) converge(s *lineSpec) {
	if s.Absent {
		delete(l.host, s.Key)
	} else {
		l.host[s.Key] = s.Value
	}
}

func (l lineImpl) Create(c *resource.Ctx, s *lineSpec, _ *lineObserved) (struct{}, error) {
	*l.calls = append(*l.calls, "create "+s.Key)
	l.converge(s)
	return struct{}{}, nil
}

func (l lineImpl) Update(c *resource.Ctx, s *lineSpec, _ lineObserved, _ struct{}) error {
	*l.calls = append(*l.calls, "update "+s.Key)
	l.converge(s)
	return nil
}

func (l lineImpl) Delete(c *resource.Ctx, s *lineSpec, _ struct{}) error {
	*l.calls = append(*l.calls, "delete "+s.Key)
	delete(l.host, s.Key)
	return nil
}

// Setting: there is nothing to delete of what is kept off the host.
func (l lineImpl) Setting(c *resource.Ctx, s *lineSpec) bool { return s.Absent }

func (l lineImpl) Conceal(c *resource.Ctx, from, to *lineSpec, o lineObserved) lineObserved {
	if !from.Sensitive {
		o.Value = to.shown(o.Value)
	}
	return o
}

// useLine registers lineImpl as the type "line" on the fixture's host.
func (f *fixture) useLine() {
	f.engine.Registry = resource.NewRegistry(resource.Define[lineSpec, lineObserved, struct{}]("line", "", false, lineImpl{host: f.host, calls: &f.calls}))
}

func lineRes(t *testing.T, s lineSpec) graph.Resource {
	r, err := graph.New("line", "a", s)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func TestSwitchingAbsentOffIsAnUpdate(t *testing.T) {
	f := newFixture(t)
	f.useLine()
	f.host["k1"] = "original"
	if got := actions(f.apply(lineRes(t, lineSpec{Key: "k1", Absent: true}))); got != "line.a:create" {
		t.Fatalf("absent: %s", got)
	}
	if _, ok := f.host["k1"]; ok {
		t.Fatalf("host: %v", f.host)
	}

	// The new spec reads it as absent, but nothing changed outside tend.
	on := lineRes(t, lineSpec{Key: "k1", Value: "v1"})
	f.calls = nil
	p := f.apply(on)
	if got := actions(p); got != "line.a:update" || p.HasDrift() || diffs(p.Changes[0].Diff) != "value <nil> -> v1" {
		t.Fatalf("switching absent off: %s %s, drift %+v", got, diffs(p.Changes[0].Diff), p.Drift)
	}
	if got := strings.Join(f.calls, ", "); got != "create k1" || f.host["k1"] != "v1" {
		t.Fatalf("calls %s, host %v", got, f.host)
	}
	if p := f.plan(on); !p.Empty() || p.HasDrift() {
		t.Fatalf("not converged: %+v", p)
	}

	// tend made it, whatever was there before it was kept off the host.
	f.apply()
	if len(f.host) != 0 {
		t.Fatalf("host after removal: %v", f.host)
	}

	// Deleted by hand is still drift: gone under the stored spec too.
	f.apply(on)
	delete(f.host, "k1")
	p = f.plan(lineRes(t, lineSpec{Key: "k1", Value: "v2"}))
	if len(p.Drift) != 1 || !p.Drift[0].Gone || actions(p) != "line.a:create" {
		t.Fatalf("deleted by hand: %s, drift %+v", actions(p), p.Drift)
	}
}

func TestDriftShownAsTheNewSpecShowsIt(t *testing.T) {
	f := newFixture(t)
	f.useLine()
	f.apply(lineRes(t, lineSpec{Key: "k1", Value: "secret"}))
	f.host["k1"] = "by-hand"

	p := f.plan(lineRes(t, lineSpec{Key: "k1", Value: "secret", Sensitive: true}))
	raw, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "secret") || strings.Contains(string(raw), "by-hand") {
		t.Fatalf("plan shows a hidden value: %s", raw)
	}
	if len(p.Drift) != 1 || diffs(p.Drift[0].Diff) != "value digest(SECRET) -> digest(BY-HAND)" {
		t.Fatalf("drift: %+v", p.Drift)
	}

	// Turning sensitive on with no change by hand: no drift, no update.
	f.apply(lineRes(t, lineSpec{Key: "k1", Value: "secret"}))
	if p := f.plan(lineRes(t, lineSpec{Key: "k1", Value: "secret", Sensitive: true})); !p.Empty() || p.HasDrift() {
		t.Fatalf("turning sensitive on: %+v", p)
	}
}

// kvNeeds is the kv type where key "u-<x>" needs the object of key "g-<x>",
// as a user needs the group of its name.
type kvNeeds struct{ kvImpl }

func (kvNeeds) Needs(s *kvSpec) []resource.Need {
	if x, ok := strings.CutPrefix(s.Key, "u-"); ok {
		return []resource.Need{{Type: "kv", ID: "g-" + x, What: "its group"}}
	}
	return nil
}

func TestNeedsComeFirst(t *testing.T) {
	f := newFixture(t)
	f.use(false, kvNeeds{f.kv()})
	plan := func(rs ...graph.Resource) error {
		_, err := f.engine.Plan(context.Background(), &graph.Graph{Resources: rs})
		return err
	}
	after := func(r graph.Resource, deps ...string) graph.Resource {
		r.DependsOn = deps
		return r
	}
	user, group := res(t, "u", "u-x", "v"), res(t, "g", "g-x", "v")
	const want = "kv.u must come after kv.g, its group: refer to it or list it in depends_on"
	// Written in either order, with no reference or depends_on between
	// them, the pair fails the plan, before anything is read.
	for _, rs := range [][]graph.Resource{{user, group}, {group, user}} {
		if err := plan(rs...); err == nil || err.Error() != want {
			t.Fatalf("err = %v", err)
		}
	}
	if f.reads != 0 {
		t.Fatalf("read %d times before failing", f.reads)
	}
	// The needed resource first, directly or through another, or as a
	// trigger; or not in the config at all.
	other := res(t, "o", "o", "v")
	inst := res(t, `g["x"]`, "g-x", "v")
	triggered := user
	triggered.TriggeredBy = []string{"kv.g"}
	for _, rs := range [][]graph.Resource{
		{after(user, "kv.g"), group},
		{group, after(user, "kv.o"), after(other, "kv.g")},
		{triggered, group},
		{user, res(t, "g2", "g-y", "v")},
		// An instance of a for_each block, by its address or the block's.
		{after(user, `kv.g["x"]`), inst},
		{after(user, "kv.g"), inst},
	} {
		if err := plan(rs...); err != nil {
			t.Fatalf("%v: %v", rs, err)
		}
	}
	// Another instance of the block is not enough.
	if err := plan(after(user, `kv.g["y"]`), inst, res(t, `g["y"]`, "g-y", "v")); err == nil || err.Error() != `kv.u must come after kv.g["x"], its group: refer to it or list it in depends_on` {
		t.Fatalf("err = %v", err)
	}
	// Removal then goes in reverse: the needing resource first.
	f.apply(after(user, "kv.g"), group)
	f.calls = nil
	f.apply()
	if got := strings.Join(f.calls, ", "); got != "delete u-x, delete g-x" {
		t.Fatalf("calls: %s", got)
	}
	// Types that need nothing return nil.
	if n := resource.Define[kvSpec, kvObserved, kvData]("kv", "", false, f.kv()).Needs(&kvSpec{Key: "u-x"}); n != nil {
		t.Fatalf("needs %v", n)
	}
}

// kvDeclared logs what each Delete sees in c.Declared: each key, with the
// value of its spec, and the key in c.Replacement.
type kvDeclared struct {
	kvImpl
	seen *[]string
}

func (k kvDeclared) Delete(c *resource.Ctx, s *kvSpec, d kvData) error {
	var declared []string
	for _, key := range slices.Sorted(maps.Keys(c.Declared)) {
		declared = append(declared, key+"="+c.Declared[key].(*kvSpec).Value)
	}
	if r, ok := c.Replacement.(*kvSpec); ok {
		declared = append(declared, "then "+r.Key)
	}
	*k.seen = append(*k.seen, s.Key+": "+strings.Join(declared, ", "))
	return k.kvImpl.Delete(c, s, d)
}

// TestDeleteSeesDeclared: a removal knows every resource the config keeps,
// with its spec, as a user's removal keeps the group of its name that a
// group resource manages; the resources leaving it, or replaced, are not
// among them.
func TestDeleteSeesDeclared(t *testing.T) {
	f := newFixture(t)
	var seen []string
	f.use(false, kvDeclared{f.kv(), &seen})
	f.apply(res(t, "a", "k1", "v"), res(t, "b", "k2", "v"))
	if p := f.apply(res(t, "b", "k3", "w"), res(t, "c", "k4", "x")); actions(p) != "kv.a:delete kv.b:replace kv.c:create" {
		t.Fatalf("got %s", actions(p))
	}
	want := []string{"k1: kv k3=w, kv k4=x", "k2: kv k3=w, kv k4=x"}
	if slices.Sort(seen); !slices.Equal(seen, want) {
		t.Fatalf("Delete saw %q, want %q", seen, want)
	}
}

// kvDeclaredFirst is kvDeclared, deleting before it replaces.
type kvDeclaredFirst struct{ kvDeclared }

func (kvDeclaredFirst) DeleteBeforeReplace() {}

// A removal also knows what is forgotten, which stays on the host, but not a
// forgotten setting, which keeps nothing. The resource that takes the place
// of what is deleted is told apart, in c.Replacement, for that delete only.
func TestDeleteSeesForgotten(t *testing.T) {
	f := newFixture(t)
	var seen []string
	f.use(false, kvDeclaredFirst{kvDeclared{f.kv(), &seen}})
	b := res(t, "b", "kb", "2")
	b.Lifecycle.OnRemove = graph.OnRemoveForget
	c := res(t, "c", "kc", "3")
	f.apply(res(t, "a", "ka", "1"), b, c)
	f.apply(res(t, "a", "ka2", "1"), c)
	f.apply(res(t, "a", "ka2", "1"))
	if got, want := strings.Join(seen, "; "), "ka: kv kb=2, kv kc=3, then ka2; kc: kv ka2=1"; got != want {
		t.Fatalf("seen %q, want %q", got, want)
	}

	f = newFixture(t)
	seen = nil
	f.use(false, struct {
		kvDeclared
		settingOff
	}{kvDeclared{f.kv(), &seen}, settingOff{}})
	b = res(t, "b", "kb", "off")
	b.Lifecycle.OnRemove = graph.OnRemoveForget
	f.apply(res(t, "a", "ka", "1"), b)
	f.apply()
	if got := strings.Join(seen, "; "); strings.Contains(got, "kb") {
		t.Fatalf("seen %q", got)
	}
}

// kvRemoving is a setting with the file /x/<key>, or none when its value is
// "bare". It logs the keys that each Create sees in c.Removing.
type kvRemoving struct {
	kvImpl
	seen *[]string
}

func (kvRemoving) Setting(*resource.Ctx, *kvSpec) bool { return true }

func (kvRemoving) OwnedFiles(_ *resource.Ctx, s *kvSpec) ([]string, error) {
	if s.Value == "bare" {
		return nil, nil
	}
	return []string{"/x/" + s.Key}, nil
}

func (k kvRemoving) Create(c *resource.Ctx, s *kvSpec, existing *kvObserved) (kvData, error) {
	*k.seen = append(*k.seen, s.Key+": "+strings.Join(slices.Sorted(maps.Keys(c.Removing)), ", "))
	return k.kvImpl.Create(c, s, existing)
}

// TestCreateSeesRemoving: a resource knows which settings with a file this apply
// removes, before it or after it, as a sysctl's drop-in goes; but not one that is
// forgotten, whose file stays, nor one without a file, which keeps nothing.
func TestCreateSeesRemoving(t *testing.T) {
	f := newFixture(t)
	var seen []string
	f.use(false, kvRemoving{f.kv(), &seen})
	forgotten := res(t, "b", "kb", "v")
	forgotten.Lifecycle.OnRemove = graph.OnRemoveForget
	f.apply(res(t, "a", "ka", "v"), forgotten, res(t, "c", "kc", "bare"), res(t, "d", "kd", "v"))
	seen = nil
	f.apply(res(t, "a", "ka2", "v"))
	if got, want := strings.Join(seen, "; "), "ka2: kv ka, kv kd"; got != want {
		t.Fatalf("seen %q, want %q", got, want)
	}
}

// settingOff makes the value "off" a setting.
type settingOff struct{}

func (settingOff) Setting(_ *resource.Ctx, s *kvSpec) bool { return s.Value == "off" }

// kvFile is the kv type that writes the whole file /x/<value>.
type kvFile struct{ kvImpl }

func (kvFile) OwnedFiles(_ *resource.Ctx, s *kvSpec) ([]string, error) {
	return []string{"/x/" + s.Value}, nil
}

func (k kvFile) Delete(c *resource.Ctx, s *kvSpec, d kvData) error {
	if p := "/x/" + s.Value; c.Managed[p] && !c.Leaving[p] {
		*k.calls = append(*k.calls, "kept "+p)
		return nil
	}
	return k.kvImpl.Delete(c, s, d)
}

// resOfType is res of another type.
func resOfType(t *testing.T, typ, name, key, value string) graph.Resource {
	r := res(t, name, key, value)
	r.Type = typ
	return r
}

// Two resources whose types write one whole file, or one that does and one
// that claims the path, fail the plan before anything is read. A type that
// edits part of the file, or shares a directory, is fine.
func TestTwoTypesWriteOneFile(t *testing.T) {
	f := newFixture(t)
	f.engine.Registry = resource.NewRegistry(
		resource.Define[kvSpec, kvObserved, kvData]("dropin", "", false, kvFile{f.kv()}),
		resource.Define[kvSpec, kvObserved, kvData]("unit", "", false, kvFile{f.kv()}),
		resource.Define[kvSpec, kvObserved, kvData]("dir", "", true, f.kv()),
		resource.Define[kvSpec, kvObserved, kvData]("tree", "", true, f.kv()),
		resource.Define[kvSpec, kvObserved, kvData]("edit", "", false, kvPaths{f.kv()}))
	for _, tc := range []struct {
		a, b graph.Resource
		want string
	}{
		{resOfType(t, "dropin", "a", "k1", "f"), resOfType(t, "unit", "b", "k2", "f"), "dropin.a and unit.b both manage /x/f: keep one"},
		{resOfType(t, "dropin", "a", "k1", "f"), resOfType(t, "dropin", "b", "k2", "f"), "dropin.a and dropin.b both manage /x/f: keep one"},
		{resOfType(t, "dir", "a", "/x/f", "v"), resOfType(t, "unit", "b", "k", "f"), "dir.a and unit.b both manage /x/f: keep one"},
		{resOfType(t, "dropin", "a", "k1", "f"), resOfType(t, "edit", "b", "f", "v"), ""},
		{resOfType(t, "dir", "a", "/x/f", "v"), resOfType(t, "tree", "b", "/x/f", "v"), ""},
		{resOfType(t, "dropin", "a", "k1", "f"), resOfType(t, "unit", "b", "k2", "g"), ""},
	} {
		f.reads = 0
		_, err := f.engine.Plan(context.Background(), graphOf(tc.a, tc.b))
		if tc.want == "" && err != nil || tc.want != "" && (err == nil || err.Error() != tc.want || f.reads != 0) {
			t.Errorf("%s, %s: err %v after %d reads, want %q", tc.a.Address(), tc.b.Address(), err, f.reads, tc.want)
		}
	}
}

// A record's removal leaves a file that a resource which stays, or was
// applied before it, writes by now, and deletes one that such a resource is
// still to write.
func TestRemovalOfAFileAnotherTypeWrites(t *testing.T) {
	f := newFixture(t)
	f.engine.Registry = resource.NewRegistry(
		resource.Define[kvSpec, kvObserved, kvData]("dropin", "", false, kvFile{f.kv()}),
		resource.Define[kvSpec, kvObserved, kvData]("unit", "", false, kvFile{f.kv()}))
	calls := func(want string, rs ...graph.Resource) {
		t.Helper()
		f.calls = nil
		f.apply(rs...)
		if got := strings.Join(f.calls, ", "); got != want {
			t.Fatalf("calls %q, want %q", got, want)
		}
	}
	old, unit := resOfType(t, "dropin", "a", "k1", "f"), resOfType(t, "unit", "b", "k2", "f")
	f.apply(old)
	calls("delete k1, create k2", unit)
	// Replaced records go last: the unit has the file by then.
	f.apply(old)
	calls("create k3, create k2, kept /x/f", resOfType(t, "dropin", "a", "k3", "g"), resOfType(t, "unit", "b", "k2", "f"))
}
