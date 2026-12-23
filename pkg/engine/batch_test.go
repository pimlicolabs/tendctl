package engine

import (
	"context"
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
