package engine

import (
	"errors"
	"slices"
	"testing"

	"github.com/pimlicolabs/tendctl/pkg/graph"
	"github.com/pimlicolabs/tendctl/pkg/resource"
)

// These hold the rule for what is on the host against what the config says: an
// action is owed to what is there, for what changed there.

// oddSource is a source whose Delete and Read can do less than they should.
type oddSource struct {
	dueSource
	stays      string          // what goes on with what the key made: Delete leaves it
	unseen     map[string]bool // Read cannot look
	unreadable map[string]bool // Read fails
}

func (k oddSource) Read(c *resource.Ctx, s *kvSpec) (kvObserved, bool, error) {
	if k.unreadable[s.Key] {
		return kvObserved{}, false, errors.New("cannot read " + s.Key)
	}
	if k.unseen[s.Key] {
		c.Unseen = true
		return kvObserved{}, false, nil
	}
	return k.dueSource.Read(c, s)
}

func (k oddSource) Delete(c *resource.Ctx, s *kvSpec, d kvData) error {
	if s.Key == k.stays {
		c.Left = true
		return nil
	}
	return k.dueSource.Delete(c, s, d)
}

// odd registers a source that is odd on the host.
func (h *dueHost) odd() *oddSource {
	k := &oddSource{dueSource: dueSource{h.kv(), h}, unseen: map[string]bool{}, unreadable: map[string]bool{}}
	h.engine.Registry["kv"] = resource.Define[kvSpec, kvObserved, kvData]("kv", "", false, k)
	return k
}

// fails applies rs, which must fail.
func (h *dueHost) fails(rs ...graph.Resource) {
	h.t.Helper()
	if _, err := h.tryApply(rs...); err == nil {
		h.t.Fatal("no error")
	}
	clear(h.fail)
}

// runs applies rs, which must run these actions and leave nothing to do.
func (h *dueHost) runs(want string, rs ...graph.Resource) {
	h.t.Helper()
	h.apply(rs...)
	if ran := h.ran(); ran != want {
		h.t.Errorf("ran %q, want %q", ran, want)
	}
	h.settled(rs...)
}

func conf(t *testing.T, value string) graph.Resource { return res(t, "conf", "conf", value) }

// While a daemon is replaced, the old one runs on. When the config goes back to
// it, it is owed what changed meanwhile, wherever the apply failed.
func TestDueToAReplacedDaemon(t *testing.T) {
	z := res(t, "z", "z", "1")
	old, now := daemon(t, "d", "d", "kv.conf restart"), daemon(t, "d", "d2", "kv.conf restart")
	for _, failing := range []string{"create d2", "create z", "delete d"} {
		h := newDueHost(t)
		h.apply(conf(t, "1"), old)
		h.fail[failing] = "before"
		h.fails(conf(t, "2"), now, z)
		if p := h.plan(conf(t, "2"), old, z); due(p) != "svc.d: restart for kv.conf" {
			t.Errorf("%s: planned %s, due %q", failing, actions(p), due(p))
		}
		h.runs("restart d", conf(t, "2"), old, z)

		// The replacement goes on: nothing is owed to it, nor to the old one.
		h = newDueHost(t)
		h.apply(conf(t, "1"), old)
		h.fail[failing] = "before"
		h.fails(conf(t, "2"), now, z)
		h.runs("", conf(t, "2"), now, z)
	}
	// Each of the two gets its own.
	h := newDueHost(t)
	h.apply(conf(t, "1"), old)
	h.fail["create d2"] = "before"
	h.fails(conf(t, "2"), now)
	h.runs("restart d", conf(t, "2"), old, daemon(t, "e", "d2", "kv.conf restart"))
}

// lastDaemon is a daemon that leaves after everything else.
type lastDaemon struct{ dueDaemon }

func (lastDaemon) DeleteLast() {}

// A daemon that was to leave the config, and comes back as its removal failed,
// is owed what changed before that.
func TestDueToADaemonThatComesBack(t *testing.T) {
	h := newDueHost(t)
	h.engine.Registry["svc"] = resource.Define[kvSpec, kvObserved, kvData]("svc", "", false, lastDaemon{dueDaemon{dueSource{h.kv(), h}}})
	d := daemon(t, "d", "d", "kv.conf restart")
	h.apply(conf(t, "1"), d)
	h.fail["delete d"] = "before"
	h.fails(conf(t, "2"))
	h.runs("restart d", conf(t, "2"), d)
}

// What is owed to a daemon that leaves is not owed to another that gets its
// name, and is up to date.
func TestDueIsNotInherited(t *testing.T) {
	h := newDueHost(t)
	a, b := daemon(t, "a", "d1", "kv.conf restart"), daemon(t, "b", "d2", "kv.conf restart")
	h.apply(conf(t, "1"), a, b)
	h.fail["trigger d2"] = "before"
	h.fails(conf(t, "2"), a, b)
	h.ran()
	h.runs("", conf(t, "2"), daemon(t, "b", "d1", "kv.conf restart"))
}

// The config named the wrong daemon: what was owed to that goes to the right
// one, which runs already.
func TestDueToTheRightDaemonAtLast(t *testing.T) {
	h := newDueHost(t)
	h.host["d"], h.fail["create typo"] = "up", "before"
	h.fails(conf(t, "1"), daemon(t, "d", "typo", "kv.conf reload"))
	h.runs("reload d", conf(t, "1"), daemon(t, "d", "d", "kv.conf reload"))
}

// A removal that fails after it deleted something owes for that, also when the
// config then says to forget the source.
func TestDueAfterAFailedRemoval(t *testing.T) {
	for _, tc := range []struct{ when, ran string }{{"after", "restart d"}, {"before", ""}} {
		h := newDueHost(t)
		h.apply(conf(t, "1"), daemon(t, "d", "d", "kv.conf restart"))
		h.fail["delete conf"] = tc.when
		h.fails(daemon(t, "d", "d"))
		g := &graph.Graph{Resources: []graph.Resource{daemon(t, "d", "d")}, Removed: []graph.Removed{{From: "kv.conf", OnRemove: graph.OnRemoveForget}}}
		h.applyGraph(g)
		if ran := h.ran(); ran != tc.ran {
			t.Errorf("failed %s it deleted: ran %q, want %q", tc.when, ran, tc.ran)
		}
		h.settled(daemon(t, "d", "d"))
	}
}

// What someone deleted by hand is no change when tend comes to remove it, or to
// replace it with what is there by now.
func TestNothingDueForWhatIsGone(t *testing.T) {
	d := daemon(t, "d", "d", "kv.conf restart")
	for name, after := range map[string][]graph.Resource{
		"removed":  {daemon(t, "d", "d")},
		"replaced": {res(t, "conf", "moved", "1"), d},
	} {
		h := newDueHost(t)
		h.apply(conf(t, "1"), d)
		delete(h.host, "conf")
		h.host["moved"] = "1"
		if p := h.plan(after...); p.Count(Trigger) != 0 {
			t.Errorf("%s: planned %s", name, actions(p))
		}
		h.runs("", after...)
	}
}

// A removal that leaves what the source made to another resource changes
// nothing: also when applies fail after it, and it runs again in each.
func TestNothingDueForWhatStays(t *testing.T) {
	h := newDueHost(t)
	h.odd().stays = "conf"
	d := daemon(t, "d", "d", "kv.c restart")
	first, second := res(t, `c["a"]`, "conf", "1"), res(t, `c["b"]`, "conf2", "1")
	h.apply(first, second, d)
	for range 2 {
		h.fail["create z"] = "before"
		h.fails(second, d, res(t, "z", "z", "1"))
	}
	h.runs("", second, d, res(t, "z", "z", "1"))
}

// A source that the plan could not see is no change when it is there after all,
// as the config says; it is when it is not.
func TestDueForASourceThePlanDidNotSee(t *testing.T) {
	for _, tc := range []struct{ value, ran string }{{"1", ""}, {"0", "restart d"}, {"", "restart d"}} {
		h := newDueHost(t)
		src := h.odd()
		server := res(t, "server", "server", "up")
		c := conf(t, "1")
		c.DependsOn = []string{"kv.server"}
		rs := []graph.Resource{server, c, daemon(t, "d", "d", "kv.conf restart")}
		h.apply(rs...)
		h.host["conf"] = tc.value
		if tc.value == "" {
			delete(h.host, "conf")
		}
		delete(h.host, "server")
		src.unseen["conf"] = true
		h.on["create server"] = func() { delete(src.unseen, "conf") }
		h.runs(tc.ran, rs...)
	}
}

// oddBatch makes its sources in one go.
type oddBatch struct {
	*oddSource
	batch kvBatch
}

func (k oddBatch) CreateBatch(c *resource.Ctx, specs []*kvSpec) (int, error) {
	return k.batch.CreateBatch(c, specs)
}

// What a batch made is a change, though its own Create finds it there: also when
// the apply ends first, and it cannot be read then.
func TestDueForABatch(t *testing.T) {
	for _, unreadable := range []bool{false, true} {
		h := newDueHost(t)
		src := h.odd()
		h.engine.Registry["kv"] = resource.Define[kvSpec, kvObserved, kvData]("kv", "", false, oddBatch{src, kvBatch{h.kv(), nil}})
		h.host["d"] = "up"
		rs := []graph.Resource{res(t, "a", "a", "1"), res(t, "b", "b", "1"), daemon(t, "d", "d", "kv.b restart")}
		if unreadable {
			h.on["create a"] = func() { src.unreadable["b"] = true }
			h.fail["create a"] = "before"
			h.fails(rs...)
			clear(h.on)
			clear(src.unreadable)
			if !slices.Contains(h.calls, "batch a+b") {
				t.Fatalf("calls %v", h.calls)
			}
		}
		h.runs("restart d", rs...)
	}
}

// The removal of a source that the plan could not see may delete it: the plan
// says that it triggers, and the apply runs the action when it did.
func TestDueForARemovalThePlanDidNotSee(t *testing.T) {
	for _, tc := range []struct{ there, ran string }{{"1", "restart d"}, {"", ""}} {
		h := newDueHost(t)
		src := h.odd()
		c := conf(t, "1")
		c.DependsOn = []string{"kv.server"}
		server := res(t, "server", "server", "up")
		h.apply(server, c, daemon(t, "d", "d", "kv.conf restart"))
		if tc.there == "" {
			delete(h.host, "conf")
		}
		delete(h.host, "server")
		src.unseen["conf"] = true
		h.on["create server"] = func() { delete(src.unseen, "conf") }
		rs := []graph.Resource{server, daemon(t, "d", "d")}
		if p := h.plan(rs...); p.Count(Trigger) != 1 {
			t.Errorf("planned %s", actions(p))
		}
		h.runs(tc.ran, rs...)
	}
}
