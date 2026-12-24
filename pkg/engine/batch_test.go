package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/pimlicolabs/tendctl/pkg/graph"
	"github.com/pimlicolabs/tendctl/pkg/resource"
	"github.com/pimlicolabs/tendctl/pkg/state"
)

// kvBatch is kv whose keys are made in one go. The value "alone" keeps a key
// out of a batch, "broken" makes its batch and its own Create fail.
type kvBatch struct {
	kvImpl
	// after runs once a batch is made; its error is the batch's.
	after func() error
}

func (k kvBatch) CreateBatch(_ *resource.Ctx, specs []*kvSpec) (int, error) {
	n := slices.IndexFunc(specs, func(s *kvSpec) bool { return s.Value == "alone" })
	if n < 0 {
		n = len(specs)
	}
	if n < 2 {
		return 0, nil
	}
	var err error
	var keys []string
	for _, s := range specs[:n] {
		keys = append(keys, s.Key)
		if s.Value == "broken" {
			err = errors.New("the batch failed")
			continue
		}
		k.set(s)
	}
	*k.calls = append(*k.calls, "batch "+strings.Join(keys, "+"))
	if k.after != nil {
		err = errors.Join(err, k.after())
	}
	return n, err
}

func (k kvBatch) Create(c *resource.Ctx, s *kvSpec, existing *kvObserved) (kvData, error) {
	if s.Value == "broken" {
		return kvData{}, errors.New("broken")
	}
	if existing != nil {
		*k.calls = append(*k.calls, "finish "+s.Key)
		return kvData{}, nil
	}
	return k.kvImpl.Create(c, s, existing)
}

// batchFixture has the batching type "kv" and a type "other".
func batchFixture(t *testing.T, after func() error) *fixture {
	f := newFixture(t)
	f.engine.Registry = resource.NewRegistry(
		resource.Define[kvSpec, kvObserved, kvData]("kv", "", false, kvBatch{f.kv(), after}),
		resource.Define[kvSpec, kvObserved, kvData]("other", "", false, f.kv()))
	return f
}

// kvs builds one resource per "[type.]key=value", named after its key.
func kvs(t *testing.T, list string) []graph.Resource {
	t.Helper()
	var out []graph.Resource
	for _, s := range strings.Fields(list) {
		typ := "kv"
		if rest, ok := strings.CutPrefix(s, "other."); ok {
			typ, s = "other", rest
		}
		key, value, _ := strings.Cut(s, "=")
		r, err := graph.New(typ, key, kvSpec{Key: key, Value: value})
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, r)
	}
	return out
}

// TestBatch: only resources to create that follow each other share a batch,
// and each is still created, and recorded, in its turn.
func TestBatch(t *testing.T) {
	for _, tc := range []struct{ name, before, config, calls string }{
		{"all", "", "a=v b=v c=v", "batch a+b+c, finish a, finish b, finish c"},
		{"one", "", "a=v", "create a"},
		{"another type between", "", "a=v b=v other.x=v c=v d=v", "batch a+b, finish a, finish b, create x, batch c+d, finish c, finish d"},
		{"another type between two", "", "a=v other.x=v b=v", "create a, create x, create b"},
		{"an unchanged one between", "b=v", "a=v b=v c=v", "batch a+c, finish a, finish c"},
		{"an unchanged one of another type between", "other.x=v", "a=v other.x=v b=v", "create a, create b"},
		{"an update between", "b=old", "a=v b=v c=v", "create a, update b, create c"},
		{"one that goes alone", "", "a=v b=v x=alone c=v d=v", "batch a+b, finish a, finish b, create x, batch c+d, finish c, finish d"},
		{"one that goes alone first", "", "x=alone a=v b=v", "create x, batch a+b, finish a, finish b"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := batchFixture(t, nil)
			f.apply(kvs(t, tc.before)...)
			f.calls = nil
			var started []string
			f.engine.OnEvent = func(ev Event) {
				if ev.Kind == "start" {
					started = append(started, ev.Address)
				}
			}
			p := f.apply(kvs(t, tc.config)...)
			if got := strings.Join(f.calls, ", "); got != tc.calls {
				t.Errorf("calls\n got %s\nwant %s", got, tc.calls)
			}
			var planned []string
			for _, ch := range p.Changes {
				planned = append(planned, ch.Address)
			}
			if !slices.Equal(started, planned) {
				t.Errorf("started %q, planned %q", started, planned)
			}
			for _, r := range kvs(t, tc.config) {
				if own := f.ownership(r.Address()); own != state.Owned {
					t.Errorf("%s is %s", r.Address(), own)
				}
			}
			if got := actions(f.plan(kvs(t, tc.config)...)); got != "" {
				t.Errorf("next plan: %s", got)
			}
		})
	}
}

// TestBatchEndsAtDependent: a resource waits for the one it depends on, also
// through one that does not change.
func TestBatchEndsAtDependent(t *testing.T) {
	for _, before := range []string{"", "b=v"} {
		f := batchFixture(t, nil)
		f.apply(kvs(t, before)...)
		f.calls = nil
		rs := kvs(t, "a=v b=v c=v d=v")
		rs[1].DependsOn = []string{"kv.a"}
		rs[2].DependsOn = []string{"kv.b"}
		f.apply(rs...)
		want := "create a, create b, batch c+d, finish c, finish d"
		if before != "" {
			want = "create a, batch c+d, finish c, finish d"
		}
		if got := strings.Join(f.calls, ", "); got != want {
			t.Errorf("before %q: calls\n got %s\nwant %s", before, got, want)
		}
	}
}

// TestBatchEndsAtDependentOnBlock: a dependency on a for_each block is one on
// each of its instances, also through one that does not change.
func TestBatchEndsAtDependentOnBlock(t *testing.T) {
	for _, before := range []string{"", "c=v"} {
		f := batchFixture(t, nil)
		config := func(list string) []graph.Resource {
			rs := kvs(t, list)
			for i, r := range rs {
				switch r.Name {
				case "a", "b":
					rs[i].Name = `base["` + r.Name + `"]`
				case "c":
					rs[i].Name = `mid["c"]`
				}
			}
			return rs
		}
		f.apply(config(before)...)
		f.calls = nil
		rs := config("a=v b=v c=v d=v e=v")
		rs[2].DependsOn = []string{"kv.base"}
		rs[3].DependsOn = []string{"kv.mid"}
		f.apply(rs...)
		want := "batch a+b, finish a, finish b, create c, batch d+e, finish d, finish e"
		if before != "" {
			want = "batch a+b, finish a, finish b, batch d+e, finish d, finish e"
		}
		if got := strings.Join(f.calls, ", "); got != want {
			t.Errorf("before %q: calls\n got %s\nwant %s", before, got, want)
		}
	}
}

// TestBatchPassesAdopted: what was there before the apply stays out of a
// batch, and is adopted. As the config wants it, it does not end the batch,
// which is of those around it: most packages of a config are on a new host,
// between those that are not. One to change ends it, and so does one that
// would be the first.
func TestBatchPassesAdopted(t *testing.T) {
	for _, tc := range []struct{ name, host, config, calls string }{
		{"as wanted", "c=v", "a=v b=v c=v d=v e=v", "batch a+b+d+e, finish a, finish b, finish c, finish d, finish e"},
		{"several", "b=v d=v", "a=v b=v c=v d=v e=v", "batch a+c+e, finish a, finish b, finish c, finish d, finish e"},
		{"to change", "c=old", "a=v b=v c=v d=v e=v", "batch a+b, finish a, finish b, finish c, batch d+e, finish d, finish e"},
		{"first", "a=v", "a=v b=v c=v", "finish a, batch b+c, finish b, finish c"},
		{"between two", "b=v", "a=v b=v c=v", "batch a+c, finish a, finish b, finish c"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := batchFixture(t, nil)
			adopted := kvs(t, tc.host)
			for _, r := range adopted {
				var s kvSpec
				if err := json.Unmarshal(r.Spec, &s); err != nil {
					t.Fatal(err)
				}
				f.host[s.Key] = s.Value
			}
			var started []string
			f.engine.OnEvent = func(ev Event) {
				if ev.Kind == "start" {
					started = append(started, ev.Address)
				}
			}
			p := f.apply(kvs(t, tc.config)...)
			if got := strings.Join(f.calls, ", "); got != tc.calls {
				t.Errorf("calls\n got %s\nwant %s", got, tc.calls)
			}
			var planned []string
			for _, ch := range p.Changes {
				planned = append(planned, ch.Address)
			}
			if !slices.Equal(started, planned) {
				t.Errorf("started %q, planned %q", started, planned)
			}
			for _, r := range kvs(t, tc.config) {
				want := state.Owned
				if slices.ContainsFunc(adopted, func(a graph.Resource) bool { return a.Address() == r.Address() }) {
					want = state.Adopted
				}
				if own := f.ownership(r.Address()); own != want {
					t.Errorf("%s is %s, want %s", r.Address(), own, want)
				}
			}
		})
	}
}

// TestBatchEndsAtDependentOnAdopted: a resource waits for what it depends on
// through one that is only adopted, too.
func TestBatchEndsAtDependentOnAdopted(t *testing.T) {
	f := batchFixture(t, nil)
	f.host["b"] = "v"
	rs := kvs(t, "a=v b=v c=v d=v")
	rs[1].DependsOn = []string{"kv.a"}
	rs[2].DependsOn = []string{"kv.b"}
	f.apply(rs...)
	if got := strings.Join(f.calls, ", "); got != "create a, finish b, batch c+d, finish c, finish d" {
		t.Errorf("calls %s", got)
	}
}

// TestBatchFailsThenStopped: of a batch that failed, each resource is applied
// by itself, so a run that is stopped does not go on with the next one. What
// the batch made is still read, with a context that has not ended.
func TestBatchFailsThenStopped(t *testing.T) {
	ctx, cancel := context.WithCancelCause(context.Background())
	defer cancel(nil)
	f := newFixture(t)
	impl := kvBatch{f.kv(), func() error { return errors.New("the batch failed") }}
	impl.onRead = func(c *resource.Ctx, s *kvSpec) {
		if c.Err() != nil {
			t.Errorf("%s is read with a context that has ended", s.Key)
		}
	}
	f.use(false, impl)
	f.engine.OnEvent = func(ev Event) {
		if ev.Kind == "done" {
			cancel(errStop)
		}
	}
	config := kvs(t, "a=v b=v c=v")
	_, err := f.engine.Apply(ctx, &graph.Graph{Resources: config}, nil)
	if err == nil || err.Error() != "stop now: stopped before kv.b; what came before it is done and recorded" {
		t.Fatalf("err = %v", err)
	}
	if got := strings.Join(f.calls, ", "); got != "batch a+b+c, finish a" {
		t.Errorf("calls %s", got)
	}
	if got := actions(f.plan(config...)); got != "" {
		t.Errorf("next plan: %s", got)
	}
}

// TestBatchEndsAtRemoval: a removal between two resources stays between them.
func TestBatchEndsAtRemoval(t *testing.T) {
	a, b, c := &item{}, &item{}, &item{}
	typ := resource.Define[kvSpec, kvObserved, kvData]("kv", "", false, kvBatch{})
	for _, it := range []*item{a, b, c} {
		it.typ, it.change = typ, &Change{Action: Create}
	}
	pl := &planned{items: []*item{a, b, c}, steps: [][]*state.Record{{{}}, nil, {{}}, nil}}
	if got := pl.batch(0); !slices.Equal(got, []*item{a, b}) {
		t.Errorf("batch of %d", len(got))
	}
	if got := pl.batch(2); !slices.Equal(got, []*item{c}) {
		t.Errorf("batch of %d", len(got))
	}
}

// TestBatchFails: the resource at fault fails in its own turn, and all that
// the batch made is recorded, also after it.
func TestBatchFails(t *testing.T) {
	f := batchFixture(t, nil)
	config := kvs(t, "a=v b=broken c=v")
	_, err := f.engine.Apply(context.Background(), &graph.Graph{Resources: config}, nil)
	if err == nil || err.Error() != "kv.b: broken" {
		t.Fatalf("err = %v", err)
	}
	if got := strings.Join(f.calls, ", "); got != "batch a+b+c, finish a" {
		t.Errorf("calls %s", got)
	}
	for _, addr := range []string{"kv.a", "kv.c"} {
		if own := f.ownership(addr); own != state.Owned {
			t.Errorf("%s is %s", addr, own)
		}
	}
	if got := actions(f.plan(config...)); got != "kv.b:create" {
		t.Errorf("next plan: %s", got)
	}
}

// TestBatchStopped: a run that ends in a batch records what the batch made,
// and finishes a batch that made everything.
func TestBatchStopped(t *testing.T) {
	for _, tc := range []struct{ name, config, fails, want, left string }{
		{"cut short", "a=v b=broken c=v", "interrupted",
			"stop now: stopped in the middle of kv.b, which can be half done: the batch failed\ninterrupted", "kv.b:create"},
		{"done all the same", "a=v b=v other.x=v", "",
			"stop now: stopped before other.x; what came before it is done and recorded", "other.x:create"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancelCause(context.Background())
			defer cancel(nil)
			f := batchFixture(t, func() error {
				cancel(errStop)
				if tc.fails != "" {
					return errors.New(tc.fails)
				}
				return nil
			})
			config := kvs(t, tc.config)
			_, err := f.engine.Apply(ctx, &graph.Graph{Resources: config}, nil)
			if !errors.Is(err, errStop) || err.Error() != tc.want {
				t.Fatalf("err = %v, want %s", err, tc.want)
			}
			if got := actions(f.plan(config...)); got != tc.left {
				t.Errorf("next plan: %s, want %s", got, tc.left)
			}
			if own := f.ownership("kv.a"); own != state.Owned {
				t.Errorf("kv.a is %s", own)
			}
		})
	}
}

// TestBatchCreatesAgain: one that was deleted by hand keeps its place in the
// order of removal, whether its turn comes or not.
func TestBatchCreatesAgain(t *testing.T) {
	for _, last := range []string{"v", "broken"} {
		f := batchFixture(t, nil)
		f.apply(kvs(t, "a=v b=v")...)
		serial := func() string {
			st, err := f.engine.Store.Load()
			if err != nil {
				t.Fatal(err)
			}
			return fmt.Sprint(st.Resources["kv.a"].Serial, st.Resources["kv.b"].Serial)
		}
		before := serial()
		delete(f.host, "a")
		delete(f.host, "b")
		f.engine.Apply(context.Background(), &graph.Graph{Resources: kvs(t, "x="+last+" a=v b=v")}, nil)
		if len(f.host) < 2 || serial() != before {
			t.Errorf("x=%s: serials %s, were %s; host %v", last, serial(), before, f.host)
		}
	}
}
