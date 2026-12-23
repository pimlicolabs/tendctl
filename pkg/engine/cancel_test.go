package engine

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/pimlicolabs/tendctl/pkg/graph"
	"github.com/pimlicolabs/tendctl/pkg/resource"
	"github.com/pimlicolabs/tendctl/pkg/state"
)

// kvCommands is kv whose operations each run a command, as real types do.
// onCreate and onRead see the key once theirs has run.
type kvCommands struct {
	kvImpl
	onCreate func(key string)
	onRead   func(key string)
}

func (k kvCommands) Read(c *resource.Ctx, s *kvSpec) (kvObserved, bool, error) {
	if _, err := c.Exec("true"); err != nil {
		return kvObserved{}, false, err
	}
	if k.onRead != nil {
		k.onRead(s.Key)
	}
	return k.kvImpl.Read(c, s)
}

func (k kvCommands) Create(c *resource.Ctx, s *kvSpec, existing *kvObserved) (kvData, error) {
	if _, err := c.Exec("true"); err != nil {
		return kvData{}, err
	}
	d, err := k.kvImpl.Create(c, s, existing)
	if k.onCreate != nil {
		k.onCreate(s.Key)
	}
	if s.Value == "slow" {
		if _, err := c.Exec("sleep", "60"); err != nil {
			// The way back: what was made goes.
			if _, uerr := c.Exec("true"); uerr != nil {
				return d, errors.Join(err, uerr)
			}
			delete(k.host, s.Key)
			return d, err
		}
	}
	return d, err
}

var errStop = errors.New("stop now")

// TestApplyStopped ends an apply's context at different moments: it stops
// there, says how far it came, records what it did, and leaves the lock free,
// and the next apply finishes the rest.
func TestApplyStopped(t *testing.T) {
	for _, tc := range []struct {
		name, value string // value of kv.b, the second of three
		onCreate    string // stop once this key is created
		onRead      string // stop at the first read of this key
		want        string // the error
		left        string // the next plan
	}{
		{name: "after a resource", value: "v", onCreate: "k1",
			want: "stop now: stopped before kv.b; what came before it is done and recorded", left: "kv.b:create kv.c:create"},
		{name: "in a command", value: "slow", onCreate: "k2",
			want: "stop now: stopped in the middle of kv.b, which can be half done: sleep: signal: interrupt", left: "kv.b:create kv.c:create"},
		{name: "after the last", value: "v", onCreate: "k3", want: "", left: ""},
		{name: "while it plans", value: "v", onRead: "k2",
			want: "stop now: nothing was changed", left: "kv.a:create kv.b:create kv.c:create"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			ctx, cancel := context.WithCancelCause(context.Background())
			defer cancel(nil)
			f.use(false, kvCommands{f.kv(),
				func(key string) {
					switch {
					case key != tc.onCreate:
					case tc.value == "slow":
						time.AfterFunc(200*time.Millisecond, func() { cancel(errStop) })
					default:
						cancel(errStop)
					}
				},
				func(key string) {
					if key == tc.onRead {
						cancel(errStop)
					}
				}})
			g := func(b string) []graph.Resource {
				return []graph.Resource{res(t, "a", "k1", "v"), res(t, "b", "k2", b), res(t, "c", "k3", "v")}
			}
			_, err := f.engine.Apply(ctx, &graph.Graph{Resources: g(tc.value)}, nil)
			switch {
			case tc.want == "" && err != nil:
				t.Fatal(err)
			case tc.want != "" && (err == nil || err.Error() != tc.want || !errors.Is(err, errStop)):
				t.Fatalf("err = %v, want %s", err, tc.want)
			}
			// What it made is recorded as made by tend: nothing is adopted.
			if got := actions(f.plan(g("v")...)); got != tc.left {
				t.Fatalf("next plan: %q, want %q", got, tc.left)
			}
			f.apply(g("v")...)
			for _, addr := range []string{"kv.a", "kv.b", "kv.c"} {
				if own := f.ownership(addr); own != state.Owned {
					t.Errorf("%s is %s", addr, own)
				}
			}
		})
	}
}

// TestRemovalStopped: removals stop between resources too.
func TestRemovalStopped(t *testing.T) {
	f := newFixture(t)
	f.apply(res(t, "a", "k1", "v"), res(t, "b", "k2", "v"))
	ctx, cancel := context.WithCancel(context.Background())
	f.engine.OnEvent = func(ev Event) {
		if ev.Kind == "done" {
			cancel()
		}
	}
	_, err := f.engine.Apply(ctx, &graph.Graph{}, nil)
	if !errors.Is(err, context.Canceled) || !strings.Contains(err.Error(), "stopped before kv.a") {
		t.Fatalf("err = %v", err)
	}
	if got := actions(f.plan()); got != "kv.a:delete" {
		t.Fatalf("got %s", got)
	}
}

// TestPlanStopped: a plan whose context ends is no plan, even when every read
// seemed to go well.
func TestPlanStopped(t *testing.T) {
	f := newFixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	f.use(false, kvCommands{f.kv(), nil, func(string) { cancel() }})
	p, err := f.engine.Plan(ctx, &graph.Graph{Resources: []graph.Resource{res(t, "a", "k1", "v")}})
	if p != nil || !errors.Is(err, context.Canceled) {
		t.Fatalf("plan %+v, err = %v", p, err)
	}
	f.plan()
}
