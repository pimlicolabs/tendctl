package engine

import (
	"encoding/json"
	"slices"
	"testing"

	"github.com/pimlicolabs/tendctl/pkg/graph"
	"github.com/pimlicolabs/tendctl/pkg/resource"
)

// followingKV is kv whose one attribute names what to follow outside the
// config, as branch does for a checkout: observed, it is the latest of that.
type followingKV struct {
	kvImpl
	latest map[string]string
	// meanwhile runs when the key "maker" is created.
	meanwhile *func()
}

func (followingKV) Follows() map[string][]string {
	return map[string][]string{"attributes": {"attributes"}}
}

// at is s with the latest of what it follows.
func (k followingKV) at(s *kvSpec) *kvSpec {
	out := *s
	if len(s.Attributes) > 0 {
		out.Attributes = []string{k.latest[s.Attributes[0]]}
	}
	return &out
}

func (k followingKV) Desired(c *resource.Ctx, s *kvSpec) (kvObserved, error) {
	return k.kvImpl.Desired(c, k.at(s))
}

func (k followingKV) Create(c *resource.Ctx, s *kvSpec, existing *kvObserved) (kvData, error) {
	if s.Key == "maker" {
		(*k.meanwhile)()
	}
	return k.kvImpl.Create(c, k.at(s), existing)
}

func (k followingKV) Update(c *resource.Ctx, s *kvSpec, current kvObserved, d kvData) error {
	to := k.at(s)
	if _, ignored := c.Ignored["attributes"]; ignored {
		to.Attributes = nil // set leaves the host's
	}
	return k.kvImpl.Update(c, to, current, d)
}

// An ignored attribute whose desired value comes from outside the config stays
// as it is when that value changes, until the config names something else to
// follow. A change of another attribute leaves it too.
func TestIgnoreChangesOfAFollowedValue(t *testing.T) {
	for _, ignore := range []string{"attributes", "all"} {
		f := newFixture(t)
		latest := map[string]string{"main": "one", "next": "seven"}
		meanwhile := func() {}
		f.use(false, followingKV{f.kv(), latest, &meanwhile})
		app := func(value, follow string, ignore ...string) graph.Resource {
			r, err := graph.New("kv", "app", kvSpec{Key: "app", Value: value, Attributes: []string{follow}})
			if err != nil {
				t.Fatal(err)
			}
			r.Lifecycle.IgnoreChanges = ignore
			return r
		}
		// step applies rs, which must do want and leave the host at what it has.
		step := func(what, want, has string, rs ...graph.Resource) {
			t.Helper()
			if got := actions(f.apply(rs...)); got != want {
				t.Fatalf("%s ignored, %s: got %q, want %q", ignore, what, got, want)
			}
			if got := f.attrs["app"]; !slices.Equal(got, []string{has}) {
				t.Fatalf("%s ignored, %s: the host has %v, want %s", ignore, what, got, has)
			}
			if p := f.plan(rs...); !p.Done() || p.HasDrift() {
				t.Fatalf("%s ignored, %s: planned again: %+v", ignore, what, p)
			}
		}

		step("created", "kv.app:create", "one", app("a", "main", ignore))
		f.attrs["app"] = []string{"zero"}
		step("changed by hand", "", "zero", app("a", "main", ignore))
		latest["main"] = "two"
		step("a newer one", "", "zero", app("a", "main", ignore))
		step("another attribute changed", "kv.app:update", "zero", app("b", "main", ignore))
		meanwhile = func() { latest["main"] = "three" }
		step("a newer one during the apply", "kv.maker:create kv.app:update", "zero", res(t, "maker", "maker", "x"), app("c", "main", ignore))
		step("the config follows another", "kv.maker:delete kv.app:update", "seven", app("c", "next", ignore))
		latest["next"] = "eight"
		step("a newer one of that", "", "seven", app("c", "next", ignore))
		step("no longer ignored", "kv.app:update", "eight", app("c", "next"))
		latest["next"] = "nine"
		step("ignored since it got a newer one", "", "eight", app("c", "next", ignore))
	}
}

// A record whose spec tend can no longer read does not say what it followed: the
// attribute stays ignored while its desired value is the one recorded.
func TestIgnoreChangesOfAFollowedValueWithAnUnreadableRecord(t *testing.T) {
	f := newFixture(t)
	latest := map[string]string{"main": "one"}
	f.use(false, followingKV{f.kv(), latest, nil})
	app, err := graph.New("kv", "app", kvSpec{Key: "app", Value: "a", Attributes: []string{"main"}})
	if err != nil {
		t.Fatal(err)
	}
	app.Lifecycle.IgnoreChanges = []string{"attributes"}
	f.apply(app)
	st, err := f.engine.Store.Load()
	if err != nil {
		t.Fatal(err)
	}
	st.Resources["kv.app"].Spec = json.RawMessage(`{"key":"app","value":"a","follow":"main"}`)
	if err := f.engine.Store.Commit(st, "kv.app"); err != nil {
		t.Fatal(err)
	}
	f.attrs["app"] = []string{"zero"}
	if p := f.plan(app); !p.Empty() {
		t.Fatalf("got %s", actions(p))
	}
	latest["main"] = "two"
	if got := actions(f.plan(app)); got != "kv.app:update" {
		t.Fatalf("got %q", got)
	}
}
