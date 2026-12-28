package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"

	"github.com/pimlicolabs/tendctl/pkg/graph"
	"github.com/pimlicolabs/tendctl/pkg/resource"
	"github.com/pimlicolabs/tendctl/pkg/state"
)

// dueHost is a host with sources, of the type kv, and daemons, of the type svc
// with the actions reload and restart. A daemon has the value "up" or "down",
// and reads what the sources hold when it starts and at each action.
type dueHost struct {
	*fixture
	// fail makes "<create|update|trigger|delete> <key>" fail: "before" it did
	// anything, or "after" all of it.
	fail map[string]string
	// on runs after what fail names.
	on map[string]func()
	// read is what each daemon has read of the sources.
	read map[string]string
	// changed is when a resource, "<type> <key>", last changed, or its daemon ran,
	// and readAt when a daemon last read, by a clock that counts these.
	changed, readAt map[string]int
	clock           int
}

func newDueHost(t *testing.T) *dueHost {
	h := &dueHost{fixture: newFixture(t), fail: map[string]string{}, on: map[string]func(){}, read: map[string]string{}, changed: map[string]int{}, readAt: map[string]int{}}
	src := dueSource{h.kv(), h, "kv"}
	h.engine.Registry = resource.NewRegistry(
		resource.Define[kvSpec, kvObserved, kvData]("kv", "", false, src),
		resource.Define[kvSpec, kvObserved, kvData]("svc", "", false, dueDaemon{dueSource{h.kv(), h, "svc"}}),
	)
	return h
}

// do runs op, "<what> <key>" of a type, which failing can prevent or follow.
func (h *dueHost) do(typ, what string, op func()) error {
	when := h.fail[what]
	if when != "before" {
		_, key, _ := strings.Cut(what, " ")
		was, had := h.host[key]
		op()
		if now, has := h.host[key]; was != now || had != has {
			h.clock++
			h.changed[typ+" "+key] = h.clock
		}
	}
	if f := h.on[what]; f != nil {
		f()
	}
	if when != "" {
		return errors.New("failed to " + what)
	}
	return nil
}

// sources is what the host's sources hold.
func (h *dueHost) sources() string {
	var out []string
	for _, k := range slices.Sorted(maps.Keys(h.host)) {
		if !strings.HasPrefix(k, "d") {
			out = append(out, k+"="+h.host[k])
		}
	}
	return strings.Join(out, " ")
}

// reads makes a daemon read the sources.
func (h *dueHost) reads(d string) {
	h.clock++
	h.read[d], h.changed["svc "+d], h.readAt["svc "+d] = h.sources(), h.clock, h.clock
}

type dueSource struct {
	kvImpl
	h   *dueHost
	typ string
}

func (k dueSource) Create(c *resource.Ctx, s *kvSpec, existing *kvObserved) (kvData, error) {
	return kvData{}, k.h.do(k.typ, "create "+s.Key, func() { k.kvImpl.Create(c, s, existing) })
}

func (k dueSource) Update(c *resource.Ctx, s *kvSpec, cur kvObserved, d kvData) error {
	return k.h.do(k.typ, "update "+s.Key, func() { k.kvImpl.Update(c, s, cur, d) })
}

func (k dueSource) Delete(c *resource.Ctx, s *kvSpec, d kvData) error {
	return k.h.do(k.typ, "delete "+s.Key, func() { k.kvImpl.Delete(c, s, d) })
}

type dueDaemon struct{ dueSource }

func (k dueDaemon) TriggerActions() []resource.TriggerAction { return svcImpl{}.TriggerActions() }

func (k dueDaemon) start(c *resource.Ctx, s *kvSpec, was string) {
	k.host[s.Key] = s.Value
	if s.Value == "up" && was != "up" {
		k.h.reads(s.Key)
		c.Started = true
	}
}

func (k dueDaemon) Create(c *resource.Ctx, s *kvSpec, existing *kvObserved) (kvData, error) {
	return kvData{}, k.h.do(k.typ, "create "+s.Key, func() {
		was := ""
		if existing != nil {
			was = existing.Value
		}
		k.start(c, s, was)
	})
}

func (k dueDaemon) Update(c *resource.Ctx, s *kvSpec, cur kvObserved, _ kvData) error {
	return k.h.do(k.typ, "update "+s.Key, func() { k.start(c, s, cur.Value) })
}

func (k dueDaemon) Trigger(c *resource.Ctx, s *kvSpec, action string) error {
	if s.Value != "up" {
		return nil
	}
	return k.h.do(k.typ, "trigger "+s.Key, func() {
		*k.triggers = append(*k.triggers, action+" "+s.Key)
		k.h.reads(s.Key)
	})
}

// daemon is svc.<name>, which is up and triggered by each address in by:
// "<address> <action>".
func daemon(t *testing.T, name, key string, by ...string) graph.Resource {
	r := service(t, by...)
	r.Name = name
	r.Spec, _ = json.Marshal(kvSpec{Key: key, Value: "up"})
	return r
}

// tryApply applies and returns the plan and the error.
func (f *fixture) tryApply(rs ...graph.Resource) (*Plan, error) {
	return f.engine.Apply(context.Background(), &graph.Graph{Resources: rs}, nil)
}

// ran returns the trigger actions that ran since the last call.
func (f *fixture) ran() string {
	out := strings.Join(f.triggers, ", ")
	f.triggers = nil
	return out
}

func (f *fixture) state() *state.State {
	f.t.Helper()
	st, err := f.engine.Store.Load()
	if err != nil {
		f.t.Fatal(err)
	}
	return st
}

// due is what a plan says is due since an earlier apply: "<address>: <action>
// for <sources>".
func due(p *Plan) string {
	var out []string
	for _, c := range p.Changes {
		if len(c.Due) > 0 {
			out = append(out, fmt.Sprintf("%s: %s for %s", c.Address, c.TriggerAction, strings.Join(slices.Sorted(maps.Keys(c.Due)), " ")))
		}
	}
	return strings.Join(out, ", ")
}

// settled fails unless nothing is left to do or due.
func (h *dueHost) settled(rs ...graph.Resource) {
	h.t.Helper()
	if p := h.plan(rs...); !p.Done() {
		h.t.Errorf("not converged: %s, due %q, unrecorded %v", actions(p), due(p), p.Unrecorded)
	}
	if st := h.state(); len(st.Due) != 0 {
		h.t.Errorf("the state still has %v due", st.Due)
	}
}

// goneImpl is lineImpl as an Absenter.
type goneImpl struct{ lineImpl }

func (goneImpl) Absent(s *lineSpec) bool { return s.Absent }

// TestDueAfterAFailure: an apply ends between a source and the action that it
// triggers, or in that action. The next plan says what is due, and the next
// apply runs it, once.
func TestDueAfterAFailure(t *testing.T) {
	conf := func(v string) graph.Resource { return res(t, "conf", "conf", v) }
	mid := func(v string) graph.Resource { return res(t, "mid", "mid", v) }
	d := daemon(t, "d", "d", "kv.conf reload")
	d.DependsOn = []string{"kv.mid"}
	for _, tc := range []struct {
		name  string
		fault func(h *dueHost, cancel func())
		plan  string // the next one
	}{
		{"the action fails", func(h *dueHost, _ func()) { h.fail["trigger d"] = "before" }, "svc.d:trigger"},
		{"the action fails at its end", func(h *dueHost, _ func()) { h.fail["trigger d"] = "after" }, "svc.d:trigger"},
		{"a resource between them fails", func(h *dueHost, _ func()) { h.fail["update mid"] = "before" }, "kv.mid:update svc.d:trigger"},
		{"the apply is stopped between them", func(h *dueHost, cancel func()) { h.on["update mid"] = cancel }, "svc.d:trigger"},
		{"the source fails, and is there", func(h *dueHost, _ func()) { h.fail["update conf"] = "after" }, "kv.mid:update svc.d:trigger"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newDueHost(t)
			h.apply(conf("1"), mid("1"), d)
			h.settled(conf("1"), mid("1"), d)
			if ran := h.ran(); ran != "" {
				t.Fatalf("ran %s for a daemon that tend started", ran)
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			tc.fault(h, cancel)
			after := []graph.Resource{conf("2"), mid("2"), d}
			if _, err := h.engine.Apply(ctx, &graph.Graph{Resources: after}, nil); err == nil {
				t.Fatal("the apply did not fail")
			}
			h.ran()
			clear(h.fail)
			clear(h.on)
			p := h.plan(after...)
			if actions(p) != tc.plan || due(p) != "svc.d: reload for kv.conf" || p.Done() || p.HasDrift() && tc.name != "the source fails, and is there" {
				t.Errorf("planned %s, due %q, drift %+v", actions(p), due(p), p.Drift)
			}
			h.apply(after...)
			if ran := h.ran(); ran != "reload d" || h.read["d"] != h.sources() {
				t.Errorf("ran %q, read %q", ran, h.read["d"])
			}
			h.settled(after...)
			h.apply(after...)
			if ran := h.ran(); ran != "" {
				t.Errorf("ran %q again", ran)
			}
		})
	}
}

// A source that failed and changed nothing owes nothing.
func TestNothingDueAfterASourceThatDidNothing(t *testing.T) {
	h := newDueHost(t)
	d := daemon(t, "d", "d", "kv.conf reload")
	h.apply(res(t, "conf", "conf", "1"), d)
	h.fail["update conf"] = "before"
	if _, err := h.tryApply(res(t, "conf", "conf", "2"), d); err == nil {
		t.Fatal("no error")
	}
	if p := h.plan(res(t, "conf", "conf", "1"), d); !p.Done() {
		t.Errorf("planned %s, due %q", actions(p), due(p))
	}
}

// TestDueOnAdoption: a daemon that already runs when tend comes to it gets its
// action when a source changed on the host in that apply. One that tend starts
// itself gets none.
func TestDueOnAdoption(t *testing.T) {
	for _, tc := range []struct {
		name         string
		conf, daemon string // on the host before; "" for not there
		plan, ran    string // the trigger, as planned and as run
	}{
		{"it runs, the source is new", "", "up", "reload by kv.conf", "reload d"},
		{"it runs, the source is changed", "0", "up", "reload by kv.conf", "reload d"},
		{"it runs, the source is only adopted", "1", "up", " by ", ""},
		{"it is stopped, the source is new", "", "down", "reload by kv.conf", ""},
		{"it is stopped, the source is only adopted", "1", "down", " by ", ""},
		{"it is not there", "", "", " by ", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newDueHost(t)
			for k, v := range map[string]string{"conf": tc.conf, "d": tc.daemon} {
				if v != "" {
					h.host[k] = v
				}
			}
			h.read["d"] = h.sources()
			rs := []graph.Resource{res(t, "conf", "conf", "1"), daemon(t, "s", "d", "kv.conf reload")}
			p := h.apply(rs...)
			if got := fired(p); got != tc.plan || due(p) != "" {
				t.Errorf("planned %q, due %q, want %q", got, due(p), tc.plan)
			}
			if ran := h.ran(); ran != tc.ran || h.read["d"] != "conf=1" {
				t.Errorf("ran %q, read %q, want %q", ran, h.read["d"], tc.ran)
			}
			h.settled(rs...)
		})
	}
}

// An apply that fails before it comes to a daemon that it is to adopt leaves
// the action due, although the daemon has no record yet: also under another
// name.
func TestDueBeforeAdoption(t *testing.T) {
	for _, name := range []string{"d", "renamed"} {
		h := newDueHost(t)
		h.host["d"], h.fail["create d"] = "up", "before"
		conf := res(t, "conf", "conf", "1")
		if _, err := h.tryApply(conf, daemon(t, "d", "d", "kv.conf reload")); err == nil {
			t.Fatal("no error")
		}
		clear(h.fail)
		after := []graph.Resource{conf, daemon(t, name, "d", "kv.conf reload")}
		if p := h.plan(after...); actions(p) != "svc."+name+":create(adopt)" || due(p) != "svc."+name+": reload for kv.conf" {
			t.Errorf("planned %s, due %q", actions(p), due(p))
		}
		h.apply(after...)
		if ran := h.ran(); ran != "reload d" {
			t.Errorf("ran %q", ran)
		}
		h.settled(after...)
	}
}

// A package starts its daemon during the apply, before the file it reads is
// there, and brings a file that the config wants gone. No plan can tell: the
// apply runs the action, and says so.
func TestDueForWhatAPackageStarted(t *testing.T) {
	for _, tc := range []struct {
		sources []string // of the daemon
		ran     string
	}{
		{[]string{"kv.conf reload"}, "reload d"},
		{[]string{"line.a restart"}, "restart d"},
		{[]string{"kv.pkg restart"}, "restart d"},
		{nil, ""},
	} {
		h := newDueHost(t)
		h.engine.Registry["line"] = resource.Define[lineSpec, lineObserved, struct{}]("line", "", false, goneImpl{lineImpl{host: h.host, calls: &h.calls}})
		h.on["create pkg"] = func() { h.host["d"], h.host["default"] = "up", "site" }
		var logs []string
		h.engine.OnEvent = func(ev Event) {
			if ev.Kind == "log" {
				logs = append(logs, ev.Address+": "+ev.Message)
			}
		}
		pkg := res(t, "pkg", "pkg", "1")
		gone := lineRes(t, lineSpec{Key: "default", Absent: true})
		gone.DependsOn = []string{"kv.pkg"}
		rs := []graph.Resource{pkg, res(t, "conf", "conf", "1"), gone, daemon(t, "s", "d", tc.sources...)}
		if p := h.apply(rs...); fired(p) != " by " {
			t.Errorf("planned %q", fired(p))
		}
		ran := h.ran()
		if _, ok := h.host["default"]; ok || ran != tc.ran {
			t.Errorf("%v: ran %q, host %v", tc.sources, ran, h.host)
		}
		want := ""
		if tc.sources != nil {
			src, action, _ := strings.Cut(tc.sources[0], " ")
			want = "svc.s: " + action + ", triggered by " + src
		}
		if got := strings.Join(logs, "; "); got != want {
			t.Errorf("logged %q, want %q", got, want)
		}
		h.settled(rs...)
	}
}

// Taking over a host where everything is as the config says triggers nothing,
// also when the daemon is managed already.
func TestNothingDueAfterATakeover(t *testing.T) {
	conf := func(v string) graph.Resource { return res(t, "conf", "conf", v) }
	for name, before := range map[string][]graph.Resource{
		"all at once":    nil,
		"the daemon was": {daemon(t, "s", "d")},
	} {
		h := newDueHost(t)
		h.host["conf"], h.host["d"], h.read["d"] = "1", "up", "conf=1"
		if before != nil {
			h.apply(before...)
		}
		rs := []graph.Resource{conf("1"), daemon(t, "s", "d", "kv.conf restart")}
		if p := h.plan(rs...); fired(p) != "" && fired(p) != " by " || p.Count(Trigger) != 0 {
			t.Errorf("%s: planned %s", name, actions(p))
		}
		h.apply(rs...)
		if ran := h.ran(); ran != "" {
			t.Errorf("%s: ran %q", name, ran)
		}
		h.settled(rs...)
		h.apply(conf("2"), rs[1])
		if ran := h.ran(); ran != "restart d" {
			t.Errorf("%s: ran %q for a change", name, ran)
		}
	}
}

// What keeps something off the host changes nothing when it finds nothing, and
// when it leaves the config.
func TestNothingDueForWhatIsNotThere(t *testing.T) {
	h := newDueHost(t)
	h.engine.Registry["line"] = resource.Define[lineSpec, lineObserved, struct{}]("line", "", false, goneImpl{lineImpl{host: h.host, calls: &h.calls}})
	h.apply(daemon(t, "d", "d"))
	gone := lineRes(t, lineSpec{Key: "default", Absent: true})
	d := daemon(t, "d", "d", "line.a restart")
	h.apply(gone, d)
	h.apply(daemon(t, "d", "d"))
	if ran := h.ran(); ran != "" {
		t.Errorf("ran %q", ran)
	}
	h.apply(gone, d)
	h.host["default"] = "by hand"
	h.apply(gone, d)
	if ran := h.ran(); ran != "restart d" {
		t.Errorf("ran %q when it deleted something", ran)
	}
	h.settled(gone, d)
}

// TestDueInALaterConfig: what is due when the config changes before the next
// apply. Each starts with a daemon that owes a reload for kv.conf, whose
// instances and names the config changes then.
func TestDueInALaterConfig(t *testing.T) {
	conf := res(t, "conf", "conf", "2")
	other := func(v string) graph.Resource { return res(t, "other", "other", v) }
	for _, tc := range []struct {
		name      string
		after     []graph.Resource
		plan, due string
		ran       string
	}{
		{"another source changes too", []graph.Resource{conf, other("2"), daemon(t, "d", "d", "kv.conf reload", "kv.other restart")},
			"kv.other:update svc.d:trigger", "svc.d: restart for kv.conf", "restart d"},
		{"the source asks for more now", []graph.Resource{conf, other("1"), daemon(t, "d", "d", "kv.conf restart", "kv.other restart")},
			"svc.d:trigger", "svc.d: restart for kv.conf", "restart d"},
		{"the source is no longer listed", []graph.Resource{conf, other("1"), daemon(t, "d", "d")},
			"svc.d:trigger", "svc.d: reload for kv.conf", "reload d"},
		{"the source leaves the config", []graph.Resource{other("1"), daemon(t, "d", "d", "kv.other restart")},
			"kv.conf:delete svc.d:trigger", "svc.d: reload for kv.conf", "reload d"},
		{"the source goes back", []graph.Resource{res(t, "conf", "conf", "1"), other("1"), daemon(t, "d", "d", "kv.conf reload", "kv.other restart")},
			"kv.conf:update svc.d:trigger", "svc.d: reload for kv.conf", "reload d"},
		{"the daemon leaves the config", []graph.Resource{conf, other("1")},
			"svc.d:delete", "", ""},
		{"the daemon is renamed", []graph.Resource{conf, other("1"), daemon(t, "e", "d", "kv.conf reload", "kv.other restart")},
			"svc.e:move", "svc.e: reload for kv.conf", "reload d"},
		{"the daemon is replaced", []graph.Resource{conf, other("1"), daemon(t, "d", "d2", "kv.conf reload", "kv.other restart")},
			"svc.d:replace", "", ""},
		{"the daemon is replaced by one that runs", []graph.Resource{conf, other("1"), daemon(t, "d", "dup", "kv.conf reload", "kv.other restart")},
			"svc.d:replace(adopt)", "svc.d: reload for kv.conf", "reload dup"},
		{"another daemon has its name", []graph.Resource{conf, other("1"), daemon(t, "d", "d2", "kv.conf reload"), daemon(t, "e", "d", "kv.conf reload")},
			"svc.d:create svc.e:move", "svc.e: reload for kv.conf", "reload d"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newDueHost(t)
			d := daemon(t, "d", "d", "kv.conf reload", "kv.other restart")
			h.host["dup"] = "up"
			h.apply(res(t, "conf", "conf", "1"), other("1"), d)
			h.fail["trigger d"] = "before"
			if _, err := h.tryApply(conf, other("1"), d); err == nil {
				t.Fatal("no error")
			}
			clear(h.fail)
			if p := h.plan(tc.after...); actions(p) != tc.plan || due(p) != tc.due {
				t.Errorf("planned %s, due %q", actions(p), due(p))
			}
			h.apply(tc.after...)
			if ran := h.ran(); ran != tc.ran {
				t.Errorf("ran %q, want %q", ran, tc.ran)
			}
			h.settled(tc.after...)
		})
	}
}

// What is due to a daemon that tend never came to, and that leaves the config,
// is dropped by an apply that a plan asks for.
func TestDueToOneThatWasNeverApplied(t *testing.T) {
	h := newDueHost(t)
	h.host["d"], h.fail["create d"] = "up", "before"
	conf, d := res(t, "conf", "conf", "1"), daemon(t, "d", "d", "kv.conf reload")
	h.tryApply(conf, d)
	clear(h.fail)
	if p := h.plan(conf); !p.Empty() || p.Done() || !slices.Equal(p.Unrecorded, []string{"svc.d"}) {
		t.Errorf("planned %s, unrecorded %v", actions(p), p.Unrecorded)
	}
	h.apply(conf)
	h.settled(conf)
	h.apply(conf, d)
	if ran := h.ran(); ran != "" {
		t.Errorf("ran %q once it is back", ran)
	}
}

// An import takes a daemon over with what is due to it.
func TestDueToOneThatIsImported(t *testing.T) {
	h := newDueHost(t)
	h.host["d"], h.fail["trigger d"] = "up", "before"
	rs := []graph.Resource{res(t, "conf", "conf", "1"), daemon(t, "d", "d", "kv.conf reload")}
	if _, err := h.tryApply(rs...); err == nil {
		t.Fatal("no error")
	}
	clear(h.fail)
	g := &graph.Graph{Resources: rs, Imports: []graph.Import{{To: "svc.d"}}}
	if p := h.applyGraph(g); actions(p) != "svc.d:import(import)" || due(p) != "svc.d: reload for kv.conf" {
		t.Errorf("planned %s, due %q", actions(p), due(p))
	}
	if ran := h.ran(); ran != "reload d" || h.ownership("svc.d") != state.Owned {
		t.Errorf("ran %q, %s", ran, h.ownership("svc.d"))
	}
	h.settled(rs...)
}

// An action that ran triggers in turn, and only then: what it triggers is due
// with it, or after it.
func TestDueInAChain(t *testing.T) {
	conf := func(v string) graph.Resource { return res(t, "conf", "conf", v) }
	a, b := daemon(t, "a", "da", "kv.conf reload"), daemon(t, "b", "db", "svc.a restart")
	for _, failing := range []string{"da", "db"} {
		h := newDueHost(t)
		h.apply(conf("1"), a, b)
		h.fail["trigger "+failing] = "before"
		if _, err := h.tryApply(conf("2"), a, b); err == nil {
			t.Fatal("no error")
		}
		clear(h.fail)
		h.ran()
		plan, wantDue, ran := "svc.a:trigger svc.b:trigger", "svc.a: reload for kv.conf", "reload da, restart db"
		if failing == "db" {
			plan, wantDue, ran = "svc.b:trigger", "svc.b: restart for svc.a", "restart db"
		}
		if p := h.apply(conf("2"), a, b); actions(p) != plan || due(p) != wantDue {
			t.Errorf("%s: planned %s, due %q", failing, actions(p), due(p))
		}
		if got := h.ran(); got != ran {
			t.Errorf("%s: ran %q, want %q", failing, got, ran)
		}
		h.settled(conf("2"), a, b)
	}
}

// A plan carries what is due in its JSON, and an apply of the saved plan fails
// once it is no longer.
func TestDueInASavedPlan(t *testing.T) {
	h := newDueHost(t)
	conf := func(v string) graph.Resource { return res(t, "conf", "conf", v) }
	d := daemon(t, "d", "d", "kv.conf reload")
	h.apply(conf("1"), d)
	h.fail["trigger d"] = "before"
	h.tryApply(conf("2"), d)
	clear(h.fail)
	raw, err := json.Marshal(h.plan(conf("2"), d))
	if err != nil {
		t.Fatal(err)
	}
	since, _ := json.Marshal(h.state().Due["svc d"].By["kv.conf"].Since)
	if want := `"action":"trigger","triggered_by":["kv.conf"],"due":{"kv.conf":` + string(since) + `},"trigger_action":"reload"`; !strings.Contains(string(raw), want) {
		t.Errorf("as JSON: %s, want %s", raw, want)
	}
	var saved Plan
	if err := json.Unmarshal(raw, &saved); err != nil {
		t.Fatal(err)
	}
	g := &graph.Graph{Resources: []graph.Resource{conf("2"), d}}
	if _, err := h.engine.Apply(context.Background(), g, &saved); err != nil || h.ran() != "reload d" {
		t.Errorf("the saved plan: %v", err)
	}
	if _, err := h.engine.Apply(context.Background(), g, &saved); !errors.Is(err, ErrPlanChanged) || h.ran() != "" {
		t.Errorf("the saved plan again: %v", err)
	}
}

// only returns read without the sources that are not in now.
func only(read, now string) string {
	return strings.Join(slices.DeleteFunc(strings.Fields(read), func(s string) bool {
		key, _, _ := strings.Cut(s, "=")
		return !strings.Contains(now, key+"=")
	}), " ")
}

// TestDueAtRandom applies random configs of two sources, which can move to
// another key, and two daemons, the second of which the first triggers, with
// failures and changes by hand. The host tells: after an apply that worked, no
// daemon runs on what a source held before tend changed it, and one that ran an
// action had reason to.
func TestDueAtRandom(t *testing.T) {
	for seed := range uint64(100) {
		t.Run(fmt.Sprint(seed), func(t *testing.T) {
			t.Parallel()
			r := rand.New(rand.NewPCG(seed, 1))
			h := newDueHost(t)
			if r.IntN(2) == 0 {
				h.host["da"], h.host["db"] = "up", "up"
			}
			var log []string
			for step := range 12 {
				var rs []graph.Resource
				var by []string
				for _, k := range []string{"x", "y"} {
					if r.IntN(4) > 0 {
						rs = append(rs, res(t, k, k+[]string{"", "2"}[r.IntN(2)], fmt.Sprint(r.IntN(3))))
						by = append(by, "kv."+k+" "+[]string{"reload", "restart"}[r.IntN(2)])
					}
				}
				if r.IntN(6) > 0 {
					a := daemon(t, []string{"a", "a2"}[r.IntN(2)], "da", by...)
					a.Lifecycle.OnRemove = graph.OnRemoveDelete
					b := daemon(t, "b", "db", append(by, a.Address()+" reload")...)
					b.Lifecycle.OnRemove = graph.OnRemoveDelete
					rs = append(rs, a, b)
				}
				withDaemons := len(rs) > 0 && rs[len(rs)-1].Type == "svc"
				clear(h.fail)
				if r.IntN(2) == 0 {
					h.fail[[]string{"create", "update", "trigger", "delete"}[r.IntN(4)]+" "+[]string{"x", "y", "da", "db"}[r.IntN(4)]] = []string{"before", "after"}[r.IntN(2)]
				}
				known := map[string]bool{} // the daemons that the state knows
				st := h.state()
				for _, rec := range allRecords(st) {
					known[rec.ID] = true
				}
				for to := range st.Due {
					known[strings.TrimPrefix(to, "svc ")] = true
				}
				p, err := h.tryApply(rs...)
				ran := h.ran()
				if !withDaemons {
					// What changes while the config has no daemon is not owed to one
					// that it adopts later.
					h.read["da"], h.read["db"] = h.sources(), h.sources()
				}
				log = append(log, fmt.Sprintf("%d: %s, due %q, fail %v: ran %q, %v", step, actions(p), due(p), h.fail, ran, err))
				fault := ""
				if err == nil {
					clear(h.fail)
					if p := h.plan(rs...); !p.Done() {
						fault = "not converged: " + actions(p)
					}
					for _, d := range []string{"da", "db"} {
						if n := strings.Count(ran, " "+d); n > 1 {
							fault = d + " ran twice"
						}
						if !known[d] && withDaemons && !strings.Contains(ran, " "+d) {
							// It never listed a source that left with this apply.
							h.read[d] = only(h.read[d], h.sources())
						}
						if withDaemons && h.read[d] != h.sources() {
							fault = fmt.Sprintf("%s has read %q, not %q", d, h.read[d], h.sources())
						}
					}
					if p.Empty() && ran != "" {
						fault = "ran without a change"
					}
				}
				if fault != "" {
					t.Fatalf("%s\n%s", fault, strings.Join(log, "\n"))
				}
			}
		})
	}
}
