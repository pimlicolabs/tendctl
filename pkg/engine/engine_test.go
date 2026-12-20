package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"sort"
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
	// Attributes is optional: an observed attribute only when it is set.
	Attributes []string `json:"attributes,omitempty"`
}

type kvObserved struct {
	Value      string   `json:"value"`
	Attributes []string `json:"attributes,omitempty"`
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
	// attrs holds each key's attributes on the host.
	attrs map[string][]string
	// calls logs creates, updates and deletes; reads counts Reads; onRead
	// sees each Read's context.
	calls  *[]string
	reads  *int
	onRead func(c *resource.Ctx, s *kvSpec)
}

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
	var d kvData
	if existing != nil {
		v := existing.Value
		d.Original = &v
	}
	k.set(s)
	if other, ok := k.sideEffects[s.Key]; ok {
		k.host[other] = "side effect"
	}
	return d, nil
}

func (k kvImpl) Update(c *resource.Ctx, s *kvSpec, _ kvObserved, _ kvData) error {
	*k.calls = append(*k.calls, "update "+s.Key)
	k.set(s)
	return nil
}

func (k kvImpl) Delete(c *resource.Ctx, s *kvSpec, own state.Ownership, d kvData) error {
	*k.calls = append(*k.calls, "delete "+s.Key)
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

// kvBackup is the kv type keeping each adopted original in a backup file,
// whose path its undo data holds, as the file types do.
type kvBackup struct{ kvImpl }

func (k kvBackup) Create(c *resource.Ctx, s *kvSpec, existing *kvObserved) (kvData, error) {
	d, err := k.kvImpl.Create(c, s, existing)
	if err != nil || d.Original == nil {
		return d, err
	}
	if err := os.MkdirAll(c.BackupDir, 0o700); err != nil {
		return d, err
	}
	backup := filepath.Join(c.BackupDir, s.Key)
	if err := os.WriteFile(backup, []byte(*d.Original), 0o600); err != nil {
		return d, err
	}
	d.Original = &backup
	return d, nil
}

// A forgotten resource's backups go with its undo data; those another
// record still names stay.
func TestForgetRemovesItsBackups(t *testing.T) {
	f := newFixture(t)
	f.use(false, kvBackup{f.kv()})
	f.host["k1"], f.host["k2"] = "secret", "other"
	a := res(t, "a", "k1", "v1")
	a.Lifecycle.OnRemove = graph.OnRemoveForget
	f.apply(a, res(t, "b", "k2", "v2"))
	dir := f.engine.Store.BackupDir()
	if got := actions(f.apply(res(t, "b", "k2", "v2"))); got != "kv.a:forget" {
		t.Fatalf("got %s", got)
	}
	if f.host["k1"] != "v1" {
		t.Fatalf("forgotten resource was touched: %v", f.host)
	}
	if _, err := os.Stat(filepath.Join(dir, "k1")); !os.IsNotExist(err) {
		t.Fatalf("forgotten resource's backup: %v", err)
	}
	if b, err := os.ReadFile(filepath.Join(dir, "k2")); err != nil || string(b) != "other" {
		t.Fatalf("other backup: %q, %v", b, err)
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

// kvRecreator is the kv type, making its own undo data of a recreate's.
type kvRecreator struct {
	kvImpl
	seen *[]string
}

func (k kvRecreator) Recreated(kept, created kvData) kvData {
	str := func(p *string) string {
		if p == nil {
			return "nil"
		}
		return *p
	}
	*k.seen = append(*k.seen, "kept "+str(kept.Original)+", created "+str(created.Original))
	merged := "merged"
	return kvData{Original: &merged}
}

func TestRecreateKeepsWhatTheTypeMakesOfTheUndoData(t *testing.T) {
	f := newFixture(t)
	var seen []string
	f.use(false, kvRecreator{f.kv(), &seen})
	f.host["k1"] = "original"
	a := res(t, "a", "k1", "v1")
	f.apply(a)
	delete(f.host, "k1")
	f.apply(a)
	if got := strings.Join(seen, "; "); got != "kept original, created nil" {
		t.Fatalf("recreated: %s", got)
	}
	// Still adopted, with the type's undo data.
	f.apply()
	if f.host["k1"] != "merged" {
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

// Two delete-first resources that swap identities: each old record goes
// before the resource that takes its identity is created, so neither takes
// the other's for an original, and the removal of neither undoes the other.
func TestReplaceDeletesFirstSwap(t *testing.T) {
	f := newFixture(t)
	f.use(false, kvFirst{f.kv()})
	f.apply(res(t, "a", "k1", "va"), res(t, "b", "k2", "vb"))
	f.calls = nil
	swapped := []graph.Resource{res(t, "a", "k2", "va"), res(t, "b", "k1", "vb")}
	p := f.apply(swapped...)
	if got := actions(p); got != "kv.a:replace kv.b:replace" {
		t.Fatalf("plan: %s", got)
	}
	if got := strings.Join(f.calls, ", "); got != "delete k1, delete k2, create k2, create k1" {
		t.Fatalf("calls: %s", got)
	}
	if f.host["k1"] != "vb" || f.host["k2"] != "va" {
		t.Fatalf("host: %v", f.host)
	}
	if p := f.plan(swapped...); !p.Empty() || p.HasDrift() {
		t.Fatalf("not converged: %+v", p)
	}
	// A chain: a takes b's old key, b moves on to a new one.
	f.calls = nil
	f.apply(res(t, "a", "k1", "va"), res(t, "b", "k3", "vb"))
	if got := strings.Join(f.calls, ", "); got != "delete k2, delete k1, create k1, create k3" {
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
	f.host["/p/adopted"] = "original"
	forget := res(t, "forget", "/p/forget", "v")
	forget.Lifecycle.OnRemove = graph.OnRemoveForget
	stay := res(t, "stay", "/p/stay", "v")
	f.apply(stay, res(t, "owned", "/p/owned", "v"), res(t, "adopted", "/p/adopted", "v"), forget)
	p := f.plan(stay)
	if got := strings.Join(*seen, " "); got != "/p/owned /p/stay" {
		t.Fatalf("managed: %s", got)
	}
	if got := actions(p); got != "kv.forget:forget kv.adopted:delete kv.owned:delete" {
		t.Fatalf("plan: %s", got)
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

type lineData struct {
	Original *string `json:"original,omitempty"`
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

func (l lineImpl) ID(s *lineSpec) string { return s.Key }

// Read: with absent, the resource always exists (tend adopts what it
// deletes); without, it exists when the key does.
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

func (l lineImpl) Create(c *resource.Ctx, s *lineSpec, _ *lineObserved) (lineData, error) {
	*l.calls = append(*l.calls, "create "+s.Key)
	var d lineData
	if v, ok := l.host[s.Key]; ok {
		d.Original = &v
	}
	l.converge(s)
	return d, nil
}

func (l lineImpl) Update(c *resource.Ctx, s *lineSpec, _ lineObserved, _ lineData) error {
	*l.calls = append(*l.calls, "update "+s.Key)
	l.converge(s)
	return nil
}

func (l lineImpl) Delete(c *resource.Ctx, s *lineSpec, _ state.Ownership, d lineData) error {
	*l.calls = append(*l.calls, "delete "+s.Key)
	if d.Original != nil {
		l.host[s.Key] = *d.Original
	} else {
		delete(l.host, s.Key)
	}
	return nil
}

func (l lineImpl) Conceal(from, to *lineSpec, o lineObserved) lineObserved {
	if !from.Sensitive {
		o.Value = to.shown(o.Value)
	}
	return o
}

// useLine registers lineImpl as the type "line" on the fixture's host.
func (f *fixture) useLine() {
	f.engine.Registry = resource.NewRegistry(resource.Define[lineSpec, lineObserved, lineData]("line", "", false, lineImpl{host: f.host, calls: &f.calls}))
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
	if got := actions(f.apply(lineRes(t, lineSpec{Key: "k1", Absent: true}))); got != "line.a:create(adopt)" {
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

	// The record kept the undo data the absent resource recorded.
	f.apply()
	if f.host["k1"] != "original" {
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
