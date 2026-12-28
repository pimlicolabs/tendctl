package engine

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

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
	k := &oddSource{dueSource: dueSource{h.kv(), h, "kv"}, unseen: map[string]bool{}, unreadable: map[string]bool{}}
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
	h.engine.Registry["svc"] = resource.Define[kvSpec, kvObserved, kvData]("svc", "", false, lastDaemon{dueDaemon{dueSource{h.kv(), h, "svc"}}})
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

// TestReplacedGoesBeforeWhatItTriggers: the old one of a replaced source goes
// once the new one is there, and before a daemon that lists the source runs its
// action, which would read both.
func TestReplacedGoesBeforeWhatItTriggers(t *testing.T) {
	site := func(key string) graph.Resource { return res(t, "site", key, "1") }
	page := func(key string) graph.Resource { return res(t, "page", key, "1") }
	instance := func(key string) graph.Resource { return res(t, `site["a"]`, key, "1") }
	// An apply that fails does so at mid, between the source and the daemon.
	mid := func(v string) graph.Resource { return res(t, "mid", "mid", v) }
	d := daemon(t, "d", "d", "kv.site reload")
	d.DependsOn = []string{"kv.mid"}
	unlisted := daemon(t, "d", "d")
	for _, tc := range []struct {
		name                  string
		before, failed, after []graph.Resource
		plan, calls           string
		ran, read             string
	}{
		{"replaced", []graph.Resource{site("app"), mid("1"), d}, nil, []graph.Resource{site("web"), mid("1"), d},
			"kv.site:replace svc.d:trigger", "create web, delete app", "reload d", "mid=1 web=1"},
		{"left by a failed apply", []graph.Resource{site("app"), mid("1"), d}, []graph.Resource{site("web"), mid("2"), d}, []graph.Resource{site("web"), mid("2"), d},
			"kv.mid:update kv.site:delete svc.d:trigger", "update mid, delete app", "reload d", "mid=2 web=1"},
		{"left by a failed apply, and replaced again", []graph.Resource{site("app"), mid("1"), d}, []graph.Resource{site("web"), mid("2"), d}, []graph.Resource{site("www"), mid("2"), d},
			"kv.site:replace kv.mid:update kv.site:delete svc.d:trigger", "create www, update mid, delete web, delete app", "reload d", "mid=2 www=1"},
		{"left by a failed apply, and renamed", []graph.Resource{site("app"), mid("1"), d}, []graph.Resource{site("web"), mid("2"), d}, []graph.Resource{page("web"), mid("2"), daemon(t, "d", "d", "kv.page reload", "kv.mid reload")},
			"kv.page:move kv.mid:update kv.site:delete svc.d:trigger", "update mid, delete app", "reload d", "mid=2 web=1"},
		{"left by a failed apply, and gone from the config", []graph.Resource{site("app"), mid("1"), d}, []graph.Resource{site("web"), mid("2"), d}, []graph.Resource{mid("2"), unlisted},
			"kv.site:delete kv.mid:update kv.site:delete svc.d:trigger", "delete web, update mid, delete app", "reload d", "mid=2"},
		{"one of a for_each", []graph.Resource{instance("app"), mid("1"), d}, nil, []graph.Resource{instance("web"), mid("1"), d},
			`kv.site["a"]:replace svc.d:trigger`, "create web, delete app", "reload d", "mid=1 web=1"},
		{"no longer listed", []graph.Resource{site("app"), mid("1"), d}, nil, []graph.Resource{site("web"), mid("1"), unlisted},
			"kv.site:replace svc.d:trigger", "create web, delete app", "reload d", "mid=1 web=1"},
		// The daemon has had its turn: its action waits until the old one is gone.
		{"no longer listed, and later in the config", []graph.Resource{site("app"), mid("1"), d}, nil, []graph.Resource{unlisted, mid("1"), site("web")},
			"kv.site:replace svc.d:trigger", "create web, delete app", "reload d", "mid=1 web=1"},
	} {
		for _, claimsPath := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, a path %v", tc.name, claimsPath), func(t *testing.T) {
				h := newDueHost(t)
				h.engine.Registry["kv"] = resource.Define[kvSpec, kvObserved, kvData]("kv", "", claimsPath, dueSource{h.kv(), h, "kv"})
				h.apply(tc.before...)
				if tc.failed != nil {
					h.fail["update mid"] = "before"
					h.fails(tc.failed...)
				}
				h.ran()
				h.calls = nil
				if got := actions(h.apply(tc.after...)); got != tc.plan {
					t.Errorf("planned %s, want %s", got, tc.plan)
				}
				if got := strings.Join(h.calls, ", "); got != tc.calls {
					t.Errorf("calls %s, want %s", got, tc.calls)
				}
				if ran := h.ran(); ran != tc.ran || h.read["d"] != tc.read {
					t.Errorf("ran %q, read %q, want %q and %q", ran, h.read["d"], tc.ran, tc.read)
				}
				h.settled(tc.after...)
			})
		}
	}
}

// lastSource and unusedSource are sources that a daemon holds until its action,
// and firstSource is one whose old one makes way for the new one.
type (
	lastSource   struct{ dueSource }
	unusedSource struct{ dueSource }
	firstSource  struct{ dueSource }
)

func (lastSource) DeleteLast()           {}
func (unusedSource) DeleteUnused()       {}
func (firstSource) DeleteBeforeReplace() {}

// newOrderHost is a dueHost with those types.
func newOrderHost(t *testing.T) *dueHost {
	h := newDueHost(t)
	src := dueSource{h.kv(), h, "kv"}
	h.engine.Registry["last"] = resource.Define[kvSpec, kvObserved, kvData]("last", "", false, lastSource{src})
	h.engine.Registry["unused"] = resource.Define[kvSpec, kvObserved, kvData]("unused", "", false, unusedSource{src})
	h.engine.Registry["first"] = resource.Define[kvSpec, kvObserved, kvData]("first", "", false, firstSource{src})
	return h
}

// order applies rs and returns what it did, each "<address>:<action>", and the
// error.
func (h *dueHost) order(rs ...graph.Resource) (string, error) {
	var order []string
	h.engine.OnEvent = func(e Event) {
		if e.Kind == "start" {
			order = append(order, e.Address+":"+string(e.Action))
		}
	}
	defer func() { h.engine.OnEvent = nil }()
	_, err := h.tryApply(rs...)
	return strings.Join(order, " "), err
}

// TestReplacedGoesAfterWhatHoldsIt: the removal of an image fails while a
// container runs it, and that of a user while a service runs as them. The old one
// of such a source goes after the action that lets go of it, and so does what the
// old one was made from. A source that nothing holds still goes before.
func TestReplacedGoesAfterWhatHoldsIt(t *testing.T) {
	for _, typ := range []string{"last", "unused"} {
		held := func(name, key, dep string) graph.Resource {
			r := resOfType(t, typ, name, key, "1")
			r.TriggeredBy = []string{dep}
			return r
		}
		d := daemon(t, "d", "d", typ+".image restart", "kv.conf restart")
		sources := func(repo, image, conf string) []graph.Resource {
			return []graph.Resource{res(t, "repo", repo, "1"), held("image", image, "kv.repo"), res(t, "conf", conf, "1"), d}
		}
		renamed := []graph.Resource{res(t, "repo", "r1", "1"), held("img", "i2", "kv.repo"), res(t, "conf", "c1", "1"),
			daemon(t, "d", "d", typ+".img restart", "kv.conf restart")}
		gone := []graph.Resource{res(t, "repo", "r1", "1"), res(t, "conf", "c1", "1"), daemon(t, "d", "d", "kv.conf restart")}
		// The daemon has had its turn when they change.
		unlisted := func(repo, image, conf string) []graph.Resource {
			return append([]graph.Resource{daemon(t, "d", "d")}, sources(repo, image, conf)[:3]...)
		}
		for _, tc := range []struct {
			name          string
			failed, after []graph.Resource // the first in the action of the daemon
			want          string
		}{
			{"alone", nil, sources("r1", "i2", "c1"), "TYPE.image:replace svc.d:trigger TYPE.image:delete"},
			{"with what it is made from", nil, sources("r2", "i2", "c1"),
				"kv.repo:replace TYPE.image:replace svc.d:trigger TYPE.image:delete kv.repo:delete"},
			{"with one that nothing holds", nil, sources("r1", "i2", "c2"),
				"TYPE.image:replace kv.conf:replace kv.conf:delete svc.d:trigger TYPE.image:delete"},
			{"no longer listed", nil, unlisted("r1", "i2", "c1"), "TYPE.image:replace svc.d:trigger TYPE.image:delete"},
			{"no longer listed, with what it is made from", nil, unlisted("r2", "i2", "c1"),
				"kv.repo:replace TYPE.image:replace svc.d:trigger TYPE.image:delete kv.repo:delete"},
			{"no longer listed, with one that nothing holds", nil, unlisted("r1", "i2", "c2"),
				"TYPE.image:replace kv.conf:replace kv.conf:delete svc.d:trigger TYPE.image:delete"},
			{"no longer listed, and left by a failed apply", unlisted("r1", "i2", "c1"), unlisted("r1", "i2", "c1"), "svc.d:trigger TYPE.image:delete"},
			{"left by a failed apply", sources("r1", "i2", "c1"), sources("r1", "i2", "c1"), "svc.d:trigger TYPE.image:delete"},
			{"left by a failed apply, and renamed", sources("r1", "i2", "c1"), renamed, "TYPE.img:move svc.d:trigger TYPE.image:delete"},
			{"left by a failed apply, and gone from the config", sources("r1", "i2", "c1"), gone, "TYPE.image:delete svc.d:trigger TYPE.image:delete"},
		} {
			t.Run(typ+", "+tc.name, func(t *testing.T) {
				h := newOrderHost(t)
				h.apply(sources("r1", "i1", "c1")...)
				if tc.failed != nil {
					h.fail["trigger d"] = "before"
					h.fails(tc.failed...)
				}
				got, err := h.order(tc.after...)
				if want := strings.ReplaceAll(tc.want, "TYPE", typ); got != want || err != nil {
					t.Errorf("got  %s, %v\nwant %s", got, err, want)
				}
				h.settled(tc.after...)
			})
		}
	}
}

// TestReplacedFileGoesBeforeItsDirectory: a directory that a daemon writes in gets
// another path, and so does the file in it. The old file goes before the action,
// which would read both, and the old directory after it.
func TestReplacedFileGoesBeforeItsDirectory(t *testing.T) {
	h := newOrderHost(t)
	src := dueSource{h.kv(), h, "kv"}
	h.engine.Registry["file"] = resource.Define[kvSpec, kvObserved, kvData]("file", "", true, src)
	h.engine.Registry["dir"] = resource.Define[kvSpec, kvObserved, kvData]("dir", "", true, unusedSource{src})
	config := func(path string) []graph.Resource {
		page := resOfType(t, "file", "page", path+"/page", "1")
		page.DependsOn = []string{"dir.site"}
		return []graph.Resource{resOfType(t, "dir", "site", path, "1"), page, daemon(t, "d", "d", "dir.site restart", "file.page restart")}
	}
	h.apply(config("/old")...)
	got, err := h.order(config("/new")...)
	if want := "dir.site:replace file.page:replace file.page:delete svc.d:trigger dir.site:delete"; got != want || err != nil {
		t.Errorf("got  %s, %v\nwant %s", got, err, want)
	}
	h.settled(config("/new")...)
}

// TestReplacedKeepsItsReplacedDependent: a source and what depends on it are both
// replaced. The old dependent goes before the old source, but not before the new
// dependent is there: what the source triggers in between waits for that, and
// when it cannot wait, the old source stays until later. One that goes sooner for
// another reason keeps nothing.
func TestReplacedKeepsItsReplacedDependent(t *testing.T) {
	after := func(r graph.Resource, deps ...string) graph.Resource {
		r.DependsOn = deps
		return r
	}
	conf := func(v string) graph.Resource { return res(t, "conf", "conf"+v, "1") }
	app := func(v string) graph.Resource { return after(res(t, "app", "app"+v, "1"), "kv.conf") }
	first := func(v string) graph.Resource {
		return after(resOfType(t, "first", "app", "app"+v, "1"), "kv.conf")
	}
	check := daemon(t, "check", "check", "kv.conf reload")
	last := after(daemon(t, "last", "last", "kv.conf reload"), "kv.app")
	server := func(v string) graph.Resource { return resOfType(t, "first", "server", "server"+v, "1") }
	mounted := func(v string) graph.Resource {
		return after(resOfType(t, "unused", "app", "app"+v, "1"), "kv.conf", "first.server")
	}
	net := after(resOfType(t, "last", "net", "net", "1"), "kv.conf")
	for _, tc := range []struct {
		name   string
		config func(v string) []graph.Resource
		want   string
	}{
		{"the action in between", func(v string) []graph.Resource { return []graph.Resource{conf(v), check, app(v)} },
			"kv.conf:replace kv.app:replace kv.app:delete kv.conf:delete svc.check:trigger"},
		{"the action after both", func(v string) []graph.Resource { return []graph.Resource{conf(v), app(v), check} },
			"kv.conf:replace kv.app:replace kv.app:delete kv.conf:delete svc.check:trigger"},
		{"the dependent needs the action", func(v string) []graph.Resource {
			return []graph.Resource{conf(v), check, after(app(v), "kv.conf", "svc.check")}
		}, "kv.conf:replace svc.check:trigger kv.app:replace kv.app:delete kv.conf:delete"},
		{"the dependent needs one action, not the other", func(v string) []graph.Resource {
			return []graph.Resource{conf(v), check, after(app(v), "kv.conf", "svc.check"), last}
		}, "kv.conf:replace svc.check:trigger kv.app:replace kv.app:delete kv.conf:delete svc.last:trigger"},
		{"another one does not", func(v string) []graph.Resource {
			return []graph.Resource{res(t, "site", "site"+v, "1"), daemon(t, "web", "web", "kv.site reload"), conf(v), check,
				after(app(v), "kv.conf", "svc.check"), after(res(t, "page", "page"+v, "1"), "kv.site")}
		}, "kv.site:replace kv.page:replace kv.page:delete kv.site:delete svc.web:trigger kv.conf:replace svc.check:trigger kv.app:replace kv.app:delete kv.conf:delete"},
		{"the dependent is what the source triggers", func(v string) []graph.Resource {
			return []graph.Resource{conf(v), daemon(t, "d", "d"+v, "kv.conf reload")}
		}, "kv.conf:replace svc.d:replace svc.d:delete kv.conf:delete"},
		{"the dependent makes way for the new one", func(v string) []graph.Resource { return []graph.Resource{conf(v), check, first(v)} },
			"kv.conf:replace first.app:delete first.app:replace kv.conf:delete svc.check:trigger"},
		{"the dependent also needs one that makes way", func(v string) []graph.Resource {
			return []graph.Resource{conf(v), server(v), mounted(v), check}
		}, "kv.conf:replace unused.app:delete first.server:delete first.server:replace unused.app:replace kv.conf:delete svc.check:trigger"},
		{"the dependent also needs one that makes way, after the action", func(v string) []graph.Resource {
			return []graph.Resource{conf(v), check, server(v), mounted(v)}
		}, "kv.conf:replace unused.app:delete first.server:delete first.server:replace kv.conf:delete svc.check:trigger unused.app:replace"},
		{"the dependent leaves, and triggers it too", func(v string) []graph.Resource {
			if v == "2" {
				return []graph.Resource{conf(v), check}
			}
			return []graph.Resource{conf(v), net, daemon(t, "check", "check", "kv.conf reload", "last.net reload")}
		}, "kv.conf:replace last.net:delete kv.conf:delete svc.check:trigger"},
		{"the dependent leaves, and triggers a later one", func(v string) []graph.Resource {
			if v == "2" {
				return []graph.Resource{conf(v), check, daemon(t, "last", "last", "kv.conf reload")}
			}
			return []graph.Resource{conf(v), net, check, daemon(t, "last", "last", "kv.conf reload", "last.net reload")}
		}, "kv.conf:replace last.net:delete kv.conf:delete svc.last:trigger svc.check:trigger"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newOrderHost(t)
			h.apply(tc.config("1")...)
			got, err := h.order(tc.config("2")...)
			if got != tc.want || err != nil {
				t.Errorf("got  %s, %v\nwant %s", got, err, tc.want)
			}
			h.settled(tc.config("2")...)

			// Whatever fails, a dependent that waits for its new one is on the
			// host, and the next apply ends it.
			waits := strings.Contains(tc.want, "kv.app:") || strings.Contains(tc.want, "svc.d:")
			for _, failing := range []string{"trigger check", "create app2", "create d2", "delete app1", "delete conf1"} {
				h := newOrderHost(t)
				h.apply(tc.config("1")...)
				h.fail[failing] = "before"
				if _, err := h.order(tc.config("2")...); err == nil {
					continue // it does not come to that
				}
				if h.host["app1"]+h.host["app2"]+h.host["d1"]+h.host["d2"] == "" && waits {
					t.Errorf("after a failure to %s the host has neither dependent: %v", failing, h.host)
				}
				clear(h.fail)
				h.apply(tc.config("2")...)
				h.settled(tc.config("2")...)
			}
		})
	}
}

// TestPlanOfManyReplaced: a block with an instance for each of many, and one that
// depends on it, are both replaced, and what the first triggers comes between
// them. The plan is there at once, whether the daemons can come later or not.
func TestPlanOfManyReplaced(t *testing.T) {
	const many = 200
	for _, tc := range []struct {
		name    string
		daemons int
		depends []string // of the block that depends on the first, half of its instances
	}{
		{"one daemon", 1, nil},
		{"a daemon for each", many, nil},
		{"a daemon for each, which some need", many, []string{"svc.d"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			config := func(v string) []graph.Resource {
				var confs, daemons, apps []graph.Resource
				for i := range many {
					instance := func(name string) (string, string) {
						return fmt.Sprintf("%s[\"%03d\"]", name, i), fmt.Sprint(name, i, "-", v)
					}
					name, key := instance("conf")
					confs = append(confs, res(t, name, key, "1"))
					name, key = instance("app")
					app := res(t, name, key, "1")
					app.DependsOn = []string{"kv.conf"}
					if i%2 == 0 {
						app.DependsOn = append(app.DependsOn, tc.depends...)
					}
					apps = append(apps, app)
					if i < tc.daemons {
						name, _ = instance("d")
						daemons = append(daemons, daemon(t, name, name, "kv.conf reload"))
					}
				}
				return slices.Concat(confs, daemons, apps)
			}
			h := newDueHost(t)
			h.apply(config("1")...)
			var p *Plan
			var err error
			planned := make(chan struct{})
			go func() {
				p, err = h.engine.Plan(context.Background(), &graph.Graph{Resources: config("2")})
				close(planned)
			}()
			select {
			case <-planned:
			case <-time.After(15 * time.Second):
				t.Fatal("no plan after 15 seconds")
			}
			if err != nil || p.Count(Replace) != 2*many || p.Count(Trigger) != tc.daemons {
				t.Errorf("%d replaced and %d triggered, %v", p.Count(Replace), p.Count(Trigger), err)
			}
		})
	}
}
