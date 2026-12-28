package engine

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"

	"github.com/pimlicolabs/tendctl/pkg/graph"
	"github.com/pimlicolabs/tendctl/pkg/resource"
)

// These hold the rule for a daemon that a config stops telling what triggers it:
// what it listed until now, and changes in the same apply, still does, wherever the
// two stand in the config.

// newLateHost is a dueHost whose sources claim their path, with a second type of
// them, link, a type of directories that put back what is in them, archive, and one
// that needs what the daemon d does, check.
func newLateHost(t *testing.T) *dueHost {
	h := newDueHost(t)
	for _, typ := range []string{"kv", "link"} {
		h.engine.Registry[typ] = resource.Define[kvSpec, kvObserved, kvData](typ, "", true, dueSource{h.kv(), h, typ})
	}
	h.engine.Registry["archive"] = resource.Define[kvSpec, kvObserved, kvData]("archive", "", true, refillSource{dueSource{h.kv(), h, "archive"}})
	h.engine.Registry["check"] = resource.Define[kvSpec, kvObserved, kvData]("check", "", false, checkSource{dueSource{h.kv(), h, "check"}})
	return h
}

type refillSource struct{ dueSource }

func (refillSource) Refills() {}

// checkSource fails until the daemon d has read its value, "<key>=<value>" of a
// source, as an exec does that asks the service.
type checkSource struct{ dueSource }

func (k checkSource) Create(c *resource.Ctx, s *kvSpec, existing *kvObserved) (kvData, error) {
	if !slices.Contains(strings.Fields(k.h.read["d"]), s.Value) {
		return kvData{}, fmt.Errorf("d has read %q, not %s", k.h.read["d"], s.Value)
	}
	return k.dueSource.Create(c, s, existing)
}

// health is a check that comes after svc.d. No daemon reads it.
func health(t *testing.T, value string) graph.Resource {
	r := resOfType(t, "check", "health", "dcheck", value)
	r.DependsOn = []string{"svc.d"}
	return r
}

// keyOf is the key of a resource of a kv type.
func keyOf(t *testing.T, r graph.Resource) string {
	var s kvSpec
	if err := json.Unmarshal(r.Spec, &s); err != nil {
		t.Fatal(err)
	}
	return s.Key
}

// configText is a config as a failing random test shows it.
func configText(t *testing.T, rs []graph.Resource) string {
	var out []string
	for _, r := range rs {
		text := r.Address() + "=" + keyOf(t, r)
		for _, src := range r.TriggeredBy {
			text += " <" + r.TriggerActions[src] + " " + src
		}
		out = append(out, text)
	}
	return strings.Join(out, "; ")
}

// fires is what a plan says of the trigger actions, in order: "<address> <action>
// by <sources>".
func fires(p *Plan) string {
	var out []string
	for _, c := range p.Changes {
		if len(c.TriggeredBy) > 0 {
			out = append(out, fmt.Sprintf("%s %s by %s", c.Address, c.TriggerAction, strings.Join(c.TriggeredBy, " ")))
		}
	}
	return strings.Join(out, ", ")
}

// TestLateTrigger: the config stops listing a source in the edit that changes it. A
// daemon whose turn comes before the change runs its action once all is done, and
// the plan shows it there.
func TestLateTrigger(t *testing.T) {
	d := func(by ...string) graph.Resource { return daemon(t, "d", "d", by...) }
	named := func(name, key, value string) graph.Resource { return res(t, name, key, value) }
	other := func(v string) graph.Resource { return res(t, "other", "other", v) }
	needsDaemon := conf(t, "2")
	needsDaemon.DependsOn = []string{"svc.d"}
	// A resource that needs the daemon, and a directory that the source needs.
	app := func(v string) graph.Resource {
		r := res(t, "app", "app", v)
		r.DependsOn = []string{"svc.d"}
		return r
	}
	inDir := conf(t, "2")
	inDir.DependsOn = []string{"kv.dir"}
	stopped := daemon(t, "d", "d", "kv.conf restart")
	stopped.Spec, _ = json.Marshal(kvSpec{Key: "d", Value: "down"})
	listed := []graph.Resource{conf(t, "1"), d("kv.conf restart")}
	for _, tc := range []struct {
		name          string
		before, after []graph.Resource
		plan, fires   string
		ran, read     string // read is what the daemon d ends with
	}{
		{"the source comes first", listed, []graph.Resource{conf(t, "2"), d()},
			"kv.conf:update svc.d:trigger", "svc.d restart by kv.conf", "restart d", "conf=2"},
		{"the daemon comes first", listed, []graph.Resource{d(), conf(t, "2")},
			"kv.conf:update svc.d:trigger", "svc.d restart by kv.conf", "restart d", "conf=2"},
		{"the source depends on the daemon now", listed, []graph.Resource{d(), needsDaemon},
			"kv.conf:update svc.d:trigger", "svc.d restart by kv.conf", "restart d", "conf=2"},
		{"the source has another path", listed, []graph.Resource{d(), named("conf", "conf2", "1")},
			"kv.conf:replace svc.d:trigger", "svc.d restart by kv.conf", "restart d", "conf2=1"},
		{"another type takes the path, first", listed, []graph.Resource{resOfType(t, "link", "conf", "conf", "2"), d()},
			"kv.conf:delete link.conf:create svc.d:trigger", "svc.d restart by kv.conf link.conf", "restart d", "conf=2"},
		{"another type takes the path, last", listed, []graph.Resource{d(), resOfType(t, "link", "conf", "conf", "2")},
			"kv.conf:delete link.conf:create svc.d:trigger", "svc.d restart by kv.conf link.conf", "restart d", "conf=2"},
		{"another type takes the path, which is cleared before", []graph.Resource{named("conf", "/a/conf", "1"), resOfType(t, "archive", "a", "/a", "1"), d("kv.conf restart")},
			[]graph.Resource{resOfType(t, "archive", "a", "/a", "1"), d(), resOfType(t, "link", "conf", "/a/conf", "2")},
			"kv.conf:delete svc.d:trigger link.conf:create svc.d:trigger", "svc.d restart by kv.conf, svc.d restart by link.conf", "restart d, restart d", "/a=1 /a/conf=2"},
		{"the source is renamed, first", listed, []graph.Resource{named("settings", "conf", "2"), d()},
			"kv.settings:update svc.d:trigger", "svc.d restart by kv.settings", "restart d", "conf=2"},
		{"the source is renamed, last", listed, []graph.Resource{d(), named("settings", "conf", "2")},
			"kv.settings:update svc.d:trigger", "svc.d restart by kv.settings", "restart d", "conf=2"},
		{"the source is renamed, and as it was", listed, []graph.Resource{d(), named("settings", "conf", "1")},
			"kv.settings:move", "", "", "conf=1"},
		{"the source is as it was", listed, []graph.Resource{d(), conf(t, "1")}, "", "", "", "conf=1"},
		{"an instance of a block that is renamed", []graph.Resource{named(`conf["a"]`, "conf", "1"), d("kv.conf restart")},
			[]graph.Resource{d(), named(`settings["a"]`, "conf", "2")},
			`kv.settings["a"]:update svc.d:trigger`, `svc.d restart by kv.settings["a"]`, "restart d", "conf=2"},
		{"two sources get each other's name", []graph.Resource{conf(t, "1"), other("1"), d("kv.conf reload")},
			[]graph.Resource{d(), named("conf", "other", "1"), named("other", "conf", "2")},
			"kv.conf:move kv.other:update svc.d:trigger", "svc.d reload by kv.other", "reload d", "conf=2 other=1"},
		{"of two, the weaker one is listed still", []graph.Resource{conf(t, "1"), other("1"), d("kv.conf restart", "kv.other reload")},
			[]graph.Resource{other("2"), d("kv.other reload"), conf(t, "2")},
			"kv.other:update svc.d:trigger kv.conf:update svc.d:trigger", "svc.d reload by kv.other, svc.d restart by kv.conf", "reload d, restart d", "conf=2 other=2"},
		{"two change after it", []graph.Resource{conf(t, "1"), other("1"), d("kv.conf restart", "kv.other reload")},
			[]graph.Resource{d(), other("2"), conf(t, "2")},
			"kv.other:update kv.conf:update svc.d:trigger", "svc.d restart by kv.conf kv.other", "restart d", "conf=2 other=2"},
		{"nothing else moves", append(slices.Clone(listed), app("1"), res(t, "dir", "etc", "1")),
			[]graph.Resource{d(), app("2"), res(t, "dir", "etc", "2"), inDir},
			"kv.app:update kv.dir:update kv.conf:update svc.d:trigger", "svc.d restart by kv.conf", "restart d", "app=2 conf=2 etc=2"},
		{"the daemon changes too", []graph.Resource{conf(t, "1"), stopped}, []graph.Resource{d(), conf(t, "2")},
			"svc.d:update kv.conf:update svc.d:trigger", "svc.d restart by kv.conf", "restart d", "conf=2"},
		{"the daemon is replaced", listed, []graph.Resource{daemon(t, "d", "d2"), conf(t, "2")},
			"svc.d:replace kv.conf:update svc.d:trigger", "svc.d restart by kv.conf", "restart d2", "conf=1"},
		{"the daemon leaves", listed, []graph.Resource{conf(t, "2")}, "svc.d:delete kv.conf:update", "", "", "conf=1"},

		// What an action triggers runs after it, also when the config stops saying so.
		{"another lists the daemon", []graph.Resource{conf(t, "1"), d("kv.conf restart"), daemon(t, "e", "e", "svc.d reload")},
			[]graph.Resource{d(), daemon(t, "e", "e", "svc.d reload"), conf(t, "2")},
			"kv.conf:update svc.d:trigger svc.e:trigger", "svc.d restart by kv.conf, svc.e reload by svc.d", "restart d, reload e", "conf=2 e=up"},
		{"another listed the daemon, and comes first", []graph.Resource{conf(t, "1"), d("kv.conf restart"), daemon(t, "e", "e", "svc.d reload", "kv.conf reload")},
			[]graph.Resource{daemon(t, "e", "e"), d(), conf(t, "2")},
			"kv.conf:update svc.d:trigger svc.e:trigger", "svc.d restart by kv.conf, svc.e reload by kv.conf svc.d", "restart d, reload e", "conf=2 e=up"},
		{"another listed the daemon, whose turn is right", []graph.Resource{conf(t, "1"), d("kv.conf restart"), daemon(t, "e", "e", "svc.d reload")},
			[]graph.Resource{daemon(t, "e", "e"), conf(t, "2"), d("kv.conf restart")},
			"kv.conf:update svc.d:trigger svc.e:trigger", "svc.d restart by kv.conf, svc.e reload by svc.d", "restart d, reload e", "conf=2 e=up"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newLateHost(t)
			h.apply(tc.before...)
			h.settled(tc.before...)
			h.ran()
			p := h.apply(tc.after...)
			if actions(p) != tc.plan || fires(p) != tc.fires {
				t.Errorf("planned %s, %q\nwant    %s, %q", actions(p), fires(p), tc.plan, tc.fires)
			}
			if ran := h.ran(); ran != tc.ran || h.read["d"] != tc.read {
				t.Errorf("ran %q, read %q, want %q and %q", ran, h.read["d"], tc.ran, tc.read)
			}
			h.settled(tc.after...)
		})
	}
}

// Two daemons whose trigger turns round in one edit: each runs its action, and that
// ends.
func TestLateTriggerThatTurnsRound(t *testing.T) {
	h := newLateHost(t)
	h.apply(conf(t, "1"), daemon(t, "a", "da", "kv.conf reload"), daemon(t, "b", "db", "svc.a restart"))
	after := []graph.Resource{conf(t, "2"), daemon(t, "b", "db", "kv.conf reload"), daemon(t, "a", "da", "svc.b restart")}
	p := h.apply(after...)
	if got := fires(p); got != "svc.b reload by kv.conf, svc.a restart by svc.b kv.conf, svc.b restart by svc.a, svc.a restart by svc.b" {
		t.Errorf("planned %s", got)
	}
	if ran := h.ran(); ran != "reload db, restart da, restart db, restart da" {
		t.Errorf("ran %q", ran)
	}
	h.settled(after...)
}

// ofItsOwn returns what a daemon read without the source mid, which it never lists.
func ofItsOwn(read string) string {
	return strings.Join(slices.DeleteFunc(strings.Fields(read), func(s string) bool { return strings.HasPrefix(s, "mid=") }), " ")
}

// TestLateTriggerAfterAFailure: an apply ends somewhere around the change of a
// source that the config no longer lists. The next one still runs the action, and
// not before what it needs is there.
func TestLateTriggerAfterAFailure(t *testing.T) {
	d := daemon(t, "d", "d")
	mid := func(v string) graph.Resource { return res(t, "mid", "mid", v) }
	link := resOfType(t, "link", "conf", "conf", "2")
	settings := res(t, "settings", "conf", "2")
	for _, tc := range []struct {
		name    string
		failing string
		after   []graph.Resource
		plan    string // the next one
		due     string
	}{
		{"before the source changes", "update mid", []graph.Resource{d, mid("2"), conf(t, "2")}, "kv.mid:update kv.conf:update svc.d:trigger", ""},
		{"before a renamed source changes", "update mid", []graph.Resource{d, mid("2"), settings}, "kv.mid:update kv.settings:update svc.d:trigger", ""},
		{"before a renamed source changes, which comes first now", "update mid", []graph.Resource{mid("2"), settings, d}, "kv.mid:update kv.settings:update svc.d:trigger", ""},
		{"after the source changed", "update mid", []graph.Resource{d, conf(t, "2"), mid("2")}, "svc.d:trigger kv.mid:update", "svc.d: restart for kv.conf"},
		{"after a new source is there beside the old one", "update mid", []graph.Resource{d, res(t, "conf", "conf2", "2"), mid("2")}, "kv.mid:update kv.conf:delete svc.d:trigger", "svc.d: restart for kv.conf"},
		{"before another type is at the path", "create conf", []graph.Resource{d, link, mid("1")}, "link.conf:create svc.d:trigger", "svc.d: restart for kv.conf link.conf"},
		{"after another type is at the path", "update mid", []graph.Resource{d, link, mid("2")}, "svc.d:trigger kv.mid:update", "svc.d: restart for kv.conf link.conf"},
		{"in the action", "trigger d", []graph.Resource{d, conf(t, "2"), mid("2")}, "svc.d:trigger", "svc.d: restart for kv.conf"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newLateHost(t)
			h.apply(conf(t, "1"), mid("1"), daemon(t, "d", "d", "kv.conf restart"))
			h.fail[tc.failing] = "before"
			h.fails(tc.after...)
			if ran := h.ran(); ran != "" {
				t.Fatalf("ran %q in the apply that failed", ran)
			}
			// One conf alone is what the daemon can work with.
			h.on["trigger d"] = func() {
				if n := strings.Count(h.read["d"], "conf"); n != 1 {
					t.Errorf("the daemon read %q", h.read["d"])
				}
			}
			if p := h.plan(tc.after...); actions(p) != tc.plan || due(p) != tc.due {
				t.Errorf("planned %s, due %q", actions(p), due(p))
			}
			h.runs("restart d", tc.after...)
			if ofItsOwn(h.read["d"]) != ofItsOwn(h.sources()) {
				t.Errorf("read %q", h.read["d"])
			}
			h.runs("", tc.after...)
		})
	}
}

// A daemon that the same edit replaces: until the new one is there, no record of it
// has the list, through any number of applies that fail. The old one can be gone by
// then, as when a source that it listed leaves the config: it is not deleted again.
func TestLateTriggerOfAReplacedDaemonAfterAFailure(t *testing.T) {
	mid := func(v string) graph.Resource { return res(t, "mid", "mid", v) }
	d := func(key string) graph.Resource { return daemon(t, "d", key) }
	forgets := d("d2")
	forgets.Lifecycle.OnRemove = graph.OnRemoveForget
	settings := res(t, "settings", "conf", "2")
	for _, tc := range []struct {
		name    string
		failing []string // in one apply after the other
		after   []graph.Resource
		plan    string // the next one
	}{
		{"before the new daemon is made", []string{"update mid"}, []graph.Resource{mid("2"), d("d2"), conf(t, "2")}, "kv.mid:update svc.d:create kv.conf:update svc.d:delete svc.d:trigger"},
		{"when it is made", []string{"create d2"}, []graph.Resource{mid("2"), d("d2"), conf(t, "2")}, "svc.d:create kv.conf:update svc.d:delete svc.d:trigger"},
		{"when it is made, twice", []string{"create d2", "create d2"}, []graph.Resource{mid("2"), d("d2"), conf(t, "2")}, "svc.d:create kv.conf:update svc.d:delete svc.d:trigger"},
		{"when it is made, with a renamed source", []string{"create d2", "create d2"}, []graph.Resource{mid("2"), d("d2"), settings}, "svc.d:create kv.settings:update svc.d:delete svc.d:trigger"},
		{"before the source changes", []string{"update conf"}, []graph.Resource{mid("2"), d("d2"), conf(t, "2")}, "kv.conf:update svc.d:delete svc.d:trigger"},
		{"when it is made and before the source changes", []string{"create d2", "update conf"}, []graph.Resource{mid("2"), d("d2"), conf(t, "2")}, "kv.conf:update svc.d:delete svc.d:trigger"},
		{"when it is made, after another source left", []string{"create d2"}, []graph.Resource{d("d2"), conf(t, "2")}, "svc.d:create kv.conf:update svc.d:trigger"},
		{"when it is made, after another source left, twice", []string{"create d2", "create d2"}, []graph.Resource{d("d2"), conf(t, "2")}, "svc.d:create kv.conf:update svc.d:trigger"},
		{"when it is made, after another source left and the old one was forgotten", []string{"create d2", "create d2"}, []graph.Resource{forgets, conf(t, "2")}, "svc.d:create kv.conf:update svc.d:trigger"},
		{"in the action", []string{"trigger d2"}, []graph.Resource{mid("2"), d("d2"), conf(t, "2")}, "svc.d:trigger"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newLateHost(t)
			h.apply(conf(t, "1"), mid("1"), daemon(t, "d", "d", "kv.conf restart", "kv.mid restart"))
			deleted := 0
			h.on["delete d"] = func() { deleted++ }
			for _, what := range tc.failing {
				h.fail[what] = "before"
				h.fails(tc.after...)
			}
			if p := h.plan(tc.after...); actions(p) != tc.plan {
				t.Errorf("planned %s", actions(p))
			}
			h.runs("restart d2", tc.after...)
			if h.read["d2"] != h.sources() {
				t.Errorf("read %q", h.read["d2"])
			}
			if deleted > 1 {
				t.Errorf("deleted the old one %d times", deleted)
			}
		})
	}
}

// Edits that differ, each in an apply that fails, and the last one in one that works:
// what the daemon listed when an apply last worked, or in an edit since, still counts.
func TestLateTriggerAfterDifferentFailures(t *testing.T) {
	mid, z := res(t, "mid", "mid", "1"), func(v string) graph.Resource { return res(t, "z", "z", v) }
	for _, on := range []string{graph.OnRemoveDelete, graph.OnRemoveForget} {
		d := func(key string, by ...string) graph.Resource {
			r := daemon(t, "d", key, by...)
			r.Lifecycle.OnRemove = on
			return r
		}
		type edit struct {
			failing string
			rs      []graph.Resource
		}
		for name, tc := range map[string]struct {
			first []graph.Resource
			edits []edit
		}{
			"replaced twice, and listed in between": {
				[]graph.Resource{conf(t, "1"), mid, z("1"), d("d", "kv.mid restart")},
				[]edit{
					{"update z", []graph.Resource{conf(t, "1"), mid, d("d2", "kv.conf restart"), z("2")}},
					{"create d3", []graph.Resource{d("d3"), conf(t, "2"), z("1")}},
				},
			},
			"replaced twice, and more listed in between": {
				[]graph.Resource{conf(t, "1"), mid, z("1"), d("d", "kv.mid restart")},
				[]edit{
					{"update z", []graph.Resource{conf(t, "1"), mid, d("d2", "kv.conf restart", "kv.mid restart"), z("2")}},
					{"create d3", []graph.Resource{d("d3"), conf(t, "2"), z("1")}},
				},
			},
			"the source renamed once the old one is gone": {
				[]graph.Resource{conf(t, "1"), mid, d("d", "kv.conf restart", "kv.mid restart")},
				[]edit{
					{"create d3", []graph.Resource{d("d3"), conf(t, "2")}},
					{"create d3", []graph.Resource{d("d3"), res(t, "settings", "conf", "2")}},
				},
			},
			"the daemon out of the config in between": {
				[]graph.Resource{conf(t, "1"), mid, z("1"), d("d", "kv.conf restart", "kv.mid restart")},
				[]edit{
					{"create d3", []graph.Resource{d("d3"), conf(t, "2"), z("1")}},
					{"update z", []graph.Resource{z("2"), conf(t, "1")}},
					{"update z", []graph.Resource{z("2"), d("d3"), conf(t, "2")}},
				},
			},
		} {
			t.Run(name+", "+on, func(t *testing.T) {
				h := newLateHost(t)
				h.apply(tc.first...)
				for _, e := range tc.edits {
					h.fail[e.failing] = "before"
					h.fails(e.rs...)
				}
				last := tc.edits[len(tc.edits)-1].rs
				h.runs("restart d3", last...)
				if h.read["d3"] != h.sources() {
					t.Errorf("read %q, there is %q", h.read["d3"], h.sources())
				}
			})
		}
	}
}

// Once the old daemon is gone and the new one could not be made, a plan says nothing
// about the old one: tend deleted it itself. What it listed is dropped when the config
// has no daemon there any more.
func TestLateTriggerOfADaemonThatIsGone(t *testing.T) {
	old := daemon(t, "d", "d", "kv.conf restart", "kv.mid restart")
	for name, tc := range map[string]struct {
		next []graph.Resource
		plan string
	}{
		"the edit is taken back":                   {[]graph.Resource{conf(t, "1"), daemon(t, "d", "d", "kv.conf restart")}, "svc.d:create"},
		"nothing says what happens to the old one": {[]graph.Resource{daemon(t, "d", "d2"), conf(t, "1")}, "svc.d:create"},
		"the daemon leaves the config":             {[]graph.Resource{conf(t, "1")}, ""},
	} {
		t.Run(name, func(t *testing.T) {
			h := newLateHost(t)
			h.host["d"] = "up" // so tend adopts it
			h.apply(conf(t, "1"), res(t, "mid", "mid", "1"), old)
			h.ran()
			d2 := daemon(t, "d", "d2")
			d2.Lifecycle.OnRemove = graph.OnRemoveDelete
			h.fail["create d2"] = "before"
			h.fails(d2, conf(t, "1"))
			p := h.plan(tc.next...)
			if actions(p) != tc.plan || p.HasDrift() || len(p.Problems) > 0 {
				t.Errorf("planned %s, drift %+v, problems %+v", actions(p), p.Drift, p.Problems)
			}
			if tc.plan == "" && !slices.Equal(p.Unrecorded, []string{"svc.d"}) {
				t.Errorf("unrecorded %v", p.Unrecorded)
			}
			h.runs("", tc.next...)
			if st := h.state(); len(st.Listed) > 0 {
				t.Errorf("the state still has %+v", st.Listed)
			}
		})
	}
}

// An action that failed because of what its source held waits for the change that
// puts that right, which would never come if the daemon went first.
func TestDueWaitsForItsSource(t *testing.T) {
	for _, after := range [][]graph.Resource{
		{daemon(t, "d", "d"), conf(t, "good")},
		{daemon(t, "d", "d"), res(t, "settings", "conf", "good")},
		{conf(t, "good"), daemon(t, "d", "d")},
	} {
		h := newLateHost(t)
		h.apply(conf(t, "1"), daemon(t, "d", "d", "kv.conf restart"))
		h.fail["trigger d"] = "before"
		h.fails(conf(t, "bad"), daemon(t, "d", "d", "kv.conf restart"))
		h.on["trigger d"] = func() {
			if h.read["d"] != "conf=good" {
				t.Errorf("the daemon read %q", h.read["d"])
			}
		}
		p := h.plan(after...)
		if src := after[len(after)-1]; src.Type == "kv" && actions(p) != src.Address()+":update svc.d:trigger" {
			t.Errorf("planned %s", actions(p))
		}
		if len(p.Changes[1].Due) != 1 {
			t.Errorf("due %q", due(p))
		}
		h.runs("restart d", after...)
	}
}

// TestLateTriggerHoldsNothingBack: an action that is due waits for the end only when
// its source is still to change after the turn of the daemon. What the config lists
// does not wait even then. A resource that needs the action would fail in each apply
// otherwise, before the end.
func TestLateTriggerHoldsNothingBack(t *testing.T) {
	d := func(by ...string) graph.Resource { return daemon(t, "d", "d", by...) }
	x := func(v string) graph.Resource { return res(t, "x", "x", v) }
	mid := func(v string) graph.Resource { return res(t, "mid", "mid", v) }
	link := resOfType(t, "link", "conf", "conf", "2")
	for _, tc := range []struct {
		name         string
		failing      string // nothing, for a first apply that fails at the check
		first, after []graph.Resource
		plan, due    string // of after
		ran          string
	}{
		{"another source changes", "update mid",
			[]graph.Resource{x("1"), d("kv.x restart"), conf(t, "2"), mid("2")},
			[]graph.Resource{x("2"), d("kv.x restart"), conf(t, "2"), mid("2"), health(t, "x=2")},
			"kv.x:update svc.d:trigger kv.mid:update check.health:create", "svc.d: restart for kv.conf", "restart d"},
		{"another source changes, and it changes again", "update mid",
			[]graph.Resource{x("1"), d("kv.x restart"), conf(t, "2"), mid("2")},
			[]graph.Resource{x("2"), d("kv.x restart"), health(t, "x=2"), conf(t, "3"), mid("2")},
			"kv.x:update svc.d:trigger check.health:create kv.conf:update kv.mid:update svc.d:trigger", "svc.d: restart for kv.conf", "restart d, restart d"},
		{"another source is due, and it changes again", "update mid",
			[]graph.Resource{x("2"), conf(t, "2"), mid("2"), d("kv.x restart", "kv.conf restart")},
			[]graph.Resource{x("2"), mid("2"), d("kv.x restart"), health(t, "x=2"), conf(t, "3")},
			"kv.mid:update svc.d:trigger check.health:create kv.conf:update svc.d:trigger", "svc.d: restart for kv.conf kv.x", "restart d, restart d"},
		{"it has changed", "",
			[]graph.Resource{x("1"), d(), conf(t, "2"), health(t, "conf=2")},
			[]graph.Resource{x("1"), d(), conf(t, "2"), health(t, "conf=2")},
			"svc.d:trigger check.health:create", "svc.d: restart for kv.conf", "restart d"},
		{"another type has its path", "",
			[]graph.Resource{x("1"), d(), link, health(t, "conf=2")},
			[]graph.Resource{x("1"), d(), link, health(t, "conf=2")},
			"svc.d:trigger check.health:create", "svc.d: restart for kv.conf link.conf", "restart d"},
		{"another type was to have its path", "create conf",
			[]graph.Resource{x("1"), d(), link, mid("1")},
			[]graph.Resource{x("1"), d(), mid("2")},
			"svc.d:trigger kv.mid:update", "svc.d: restart for kv.conf link.conf", "restart d"},
		{"another type was to have its path, and it is back", "create conf",
			[]graph.Resource{x("1"), d(), link, mid("1")},
			[]graph.Resource{x("1"), d(), conf(t, "3"), mid("1")},
			"kv.conf:create svc.d:trigger", "svc.d: restart for kv.conf link.conf", "restart d"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newLateHost(t)
			h.apply(x("1"), conf(t, "1"), mid("1"), d("kv.conf restart", "kv.x restart"))
			if tc.failing != "" {
				h.fail[tc.failing] = "before"
			}
			h.fails(tc.first...)
			if ran := h.ran(); ran != "" {
				t.Fatalf("ran %q in the apply that failed", ran)
			}
			if p := h.plan(tc.after...); actions(p) != tc.plan || due(p) != tc.due {
				t.Errorf("planned %s, due %q\nwant    %s, due %q", actions(p), due(p), tc.plan, tc.due)
			}
			if _, err := h.tryApply(tc.after...); err != nil {
				t.Fatal(err)
			}
			if ran := h.ran(); ran != tc.ran || ofItsOwn(h.read["d"]) != ofItsOwn(h.sources()) {
				t.Errorf("ran %q, read %q", ran, h.read["d"])
			}
			h.settled(tc.after...)
		})
	}
}

// lastChecked is kvChecked as a type that leaves the config after everything else.
type lastChecked struct{ kvChecked }

func (lastChecked) DeleteLast() {}

// What such an action may have to let go of is removed after it, and the check of
// that removal knows.
func TestLateTriggerBeforeWhatIsRemovedLast(t *testing.T) {
	h := newLateHost(t)
	var checked []string
	h.engine.Registry["kv"] = resource.Define[kvSpec, kvObserved, kvData]("kv", "", false, lastChecked{kvChecked{h.kv(), &checked}})
	source := func(v string) graph.Resource { return resOfType(t, "link", "conf", "conf", v) }
	h.apply(res(t, "tap", "tap", "1"), source("1"), daemon(t, "d", "d", "link.conf restart"))
	after := []graph.Resource{daemon(t, "d", "d"), source("2")}
	if p := h.plan(after...); actions(p) != "link.conf:update svc.d:trigger kv.tap:delete" || strings.Join(checked, ", ") != "tap+" {
		t.Errorf("planned %s, checked %q", actions(p), checked)
	}
	h.runs("restart d", after...)
}

// Ctrl-C before the last actions leaves them due.
func TestLateTriggerStopped(t *testing.T) {
	h := newLateHost(t)
	h.apply(conf(t, "1"), daemon(t, "d", "d", "kv.conf restart"))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	h.on["update conf"] = cancel
	after := []graph.Resource{daemon(t, "d", "d"), conf(t, "2")}
	if _, err := h.engine.Apply(ctx, &graph.Graph{Resources: after}, nil); err == nil || h.ran() != "" {
		t.Fatalf("err = %v", err)
	}
	clear(h.on)
	h.runs("restart d", after...)
}

// The plan of an update and a late action of one resource, against another: each
// difference is named.
func TestPlanDifferencesOfTwoChanges(t *testing.T) {
	update, late := Change{Address: "svc.d", Action: Update}, Change{Address: "svc.d", Action: Trigger, TriggerAction: "reload"}
	restart := late
	restart.TriggerAction = "restart"
	for want, now := range map[string][]Change{
		"change svc.d again: in the approved plan (trigger), not any more": {update},
		`change svc.d again: trigger_action was "reload", now "restart"`:   {update, restart},
		"the same changes, in a different order":                           {update, late},
		`change svc.d: action was "update", now "trigger"; trigger_action was (none), now "reload"; change svc.d again: in the approved plan (trigger), not any more`: {late},
	} {
		if got := strings.Join(planDifferences(&Plan{Changes: []Change{update, late}}, &Plan{Changes: now}), "; "); got != want {
			t.Errorf("got  %s\nwant %s", got, want)
		}
	}
}

// TestLateAtRandom applies random configs of two sources and two daemons, in any
// order, with lists that come and go, sources that get another name or path, daemons
// that are replaced and deleted or forgotten, and failures. The host tells: after an apply that worked, each
// daemon has read, or run its action after, every change of what it listed, now or
// until now. A resource that comes after a daemon finds that it has read what it lists
// now.
func TestLateAtRandom(t *testing.T) {
	for seed := range uint64(300) {
		t.Run(fmt.Sprint(seed), func(t *testing.T) {
			t.Parallel()
			r := rand.New(rand.NewPCG(seed, 2))
			pick := func(s ...string) string { return s[r.IntN(len(s))] }
			h := newLateHost(t)
			var log []string
			// By the address of each daemon, and then by "<type> <key>": known has what
			// it listed as of the last apply that worked, and tried also what one that
			// failed since had. By its "<type> <key>", missed has when what it has not
			// read yet changed.
			daemons := map[string][]string{"svc.a": {"svc da", "svc da2", "svc da3"}, "svc.b": {"svc db", "svc db2", "svc db3"}}
			known, tried, missed := map[string]map[string]bool{}, map[string]map[string]bool{}, map[string]map[string]int{}
			for d, keys := range daemons {
				known[d], tried[d] = map[string]bool{}, map[string]bool{}
				for _, k := range keys {
					missed[k] = map[string]int{}
				}
			}
			there := map[string]bool{} // what has a record
			for step := range 12 {
				ids := map[string]string{}
				for _, d := range []string{"svc.a", "svc.b"} {
					ids[d] = pick(daemons[d][0], daemons[d][0], daemons[d][0], daemons[d][1], daemons[d][2])
				}
				var rs []graph.Resource
				for _, k := range []string{"x", "y"} {
					if r.IntN(8) == 0 {
						continue
					}
					s := resOfType(t, pick("kv", "kv", "kv", "link"), pick(k, k, k+"new"), pick(k, k, k+"2"), fmt.Sprint(r.IntN(3)))
					rs, ids[s.Address()] = append(rs, s), s.Type+" "+keyOf(t, s)
				}
				lists := func(others ...string) (by []string) {
					for _, s := range rs {
						if s.Type != "svc" {
							others = append(others, s.Address())
						}
					}
					for _, addr := range others {
						if r.IntN(2) == 0 {
							by = append(by, addr+" "+pick("reload", "restart"))
						}
					}
					return by
				}
				first, second := "a", "b"
				if r.IntN(2) == 0 {
					first, second = second, first
				}
				daemonOf := func(name string, by []string) graph.Resource {
					d := daemon(t, name, strings.TrimPrefix(ids["svc."+name], "svc "), by...)
					d.Lifecycle.OnRemove = pick(graph.OnRemoveDelete, graph.OnRemoveDelete, graph.OnRemoveForget) // also of one that a failed apply made
					return d
				}
				rs = append(rs, daemonOf(first, lists()), daemonOf(second, lists("svc."+first)))
				user := res(t, "user", "duser", fmt.Sprint(r.IntN(3)))
				user.DependsOn = []string{"svc." + first}
				rs = append(rs, user)
				r.Shuffle(len(rs), func(i, j int) { rs[i], rs[j] = rs[j], rs[i] })
				clear(h.fail)
				if r.IntN(2) == 0 {
					h.fail[pick("create", "update", "trigger", "delete")+" "+pick("x", "y", "x2", "y2", "da", "db", "da2", "db2", "da3", "db3")] = pick("before", "after")
				}

				// One that a failed create left running has no record. When the config
				// names another one instead, someone removes it.
				for d, keys := range daemons {
					for _, k := range keys {
						if k != ids[d] && !there[k] {
							delete(h.host, strings.TrimPrefix(k, "svc "))
						}
					}
				}

				began := h.clock
				var faults []string
				for _, s := range rs {
					if s.Address() != "svc."+first {
						continue
					}
					d := "svc." + first
					h.on["create duser"] = func() {
						for _, src := range s.TriggeredBy {
							at := h.changed[ids[src]]
							if at > h.readAt[ids[d]] && (at > began || missed[ids[d]][ids[src]] > 0) {
								faults = append(faults, fmt.Sprintf("%s has not read %s before what needs it", d, src))
							}
						}
					}
					h.on["update duser"] = h.on["create duser"]
				}
				p, err := h.tryApply(rs...)
				ran := h.ran()
				log = append(log, fmt.Sprintf("%d: [%s]: %s, %s; due %q, fail %v: ran %q, %v", step, configText(t, rs), actions(p), fires(p), due(p), h.fail, ran, err))
				now := map[string]map[string]bool{}
				for _, r := range rs {
					if r.Type != "svc" {
						continue
					}
					d := r.Address()
					now[d] = map[string]bool{}
					for _, src := range r.TriggeredBy {
						now[d][ids[src]], tried[d][ids[src]] = true, true
					}
				}
				// An action that failed has still to run, though it can have done its work.
				for what := range h.fail {
					if d, ok := strings.CutPrefix(what, "trigger "); ok && err != nil {
						delete(h.changed, "svc "+d)
					}
				}
				// The old one of a replaced daemon goes before what it depended on. So the
				// old one of a source that is replaced as well can go after the turn of a
				// daemon that lists it.
				holds := slices.ContainsFunc(p.Changes, func(c Change) bool { return c.Type == "svc" && c.Action != Update && c.Action != Trigger })
				for d, keys := range daemons {
					// Of two that trigger each other, by what the config says and said
					// before, one is the last.
					other := map[string]string{"svc.a": "svc.b", "svc.b": "svc.a"}[d]
					lists := func(d, other string) bool {
						return slices.ContainsFunc(daemons[other], func(k string) bool { return tried[d][k] })
					}
					both := lists(d, other) && lists(other, d)
					for _, k := range keys {
						for src, at := range h.changed {
							if at > began && (k == ids[d] && now[d][src] || known[d][src]) && !(both && slices.Contains(daemons[other], src)) {
								missed[k][src] = at
							}
						}
						maps.DeleteFunc(missed[k], func(src string, at int) bool {
							_, key, _ := strings.Cut(src, " ")
							return at < h.readAt[k] || holds && h.host[key] == ""
						})
					}
					if err == nil && len(missed[ids[d]]) > 0 {
						faults = append(faults, fmt.Sprintf("%s has not read %v", d, missed[ids[d]]))
					}
					planned := 0
					for _, c := range p.Changes {
						if c.Address == d && len(c.TriggeredBy) > 0 {
							planned++
						}
					}
					if n := strings.Count(ran, " d"+strings.TrimPrefix(d, "svc.")); n > planned {
						faults = append(faults, fmt.Sprintf("%s ran its action %d times, planned %d", d, n, planned))
					}
				}
				st := h.state()
				there = map[string]bool{}
				for _, rec := range allRecords(st) {
					there[rec.Type+" "+rec.ID] = true
				}
				// One that tend forgot is someone else's to remove.
				for _, c := range p.Changes {
					for _, k := range daemons[c.Address] {
						if (c.Action == Forget || c.OldAction == Forget) && k != ids[c.Address] && !there[k] {
							delete(h.host, strings.TrimPrefix(k, "svc "))
						}
					}
				}
				for d := range daemons {
					if err == nil {
						known[d], tried[d] = now[d], maps.Clone(now[d])
					}
					// What is made later at the path of one that is gone is another one.
					maps.DeleteFunc(known[d], func(src string, _ bool) bool { return !there[src] })
				}
				if err == nil {
					clear(h.fail)
					if p := h.plan(rs...); !p.Done() {
						faults = append(faults, "not converged: "+actions(p))
					}
					if len(st.Due) > 0 {
						faults = append(faults, "still due")
					}
				}
				if len(faults) > 0 {
					t.Fatalf("%s\n%s", strings.Join(faults, "\n"), strings.Join(log, "\n"))
				}
			}
		})
	}
}
