package fleet

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pimlicolabs/tendctl/pkg/engine"
	"github.com/pimlicolabs/tendctl/pkg/facts"
	"github.com/pimlicolabs/tendctl/pkg/graph"
	"github.com/pimlicolabs/tendctl/pkg/provider"
	"github.com/pimlicolabs/tendctl/pkg/target"
)

var errFailed = errors.New("it failed")

// host is a fake host. Its plan creates every resource of its graph.
type host struct {
	target.Target // nil: nothing else is called
	name          string
	factsErr      error
	planErr       error
	problem       bool
	done          bool // the plan has nothing to do
	forgot        bool // the plan has only what an apply that failed forgot
	logs          int  // how many messages Apply sends
	// apply runs in Apply, if it is set.
	apply func(ctx context.Context) error

	facts, applies, closed atomic.Int32
}

func (h *host) Facts(ctx context.Context) (facts.Facts, error) {
	h.facts.Add(1)
	f := *testFacts // with the interfaces of every other host
	f.Hostname = h.name
	return f, h.factsErr
}

func (h *host) Plan(ctx context.Context, g *graph.Graph) (*engine.Plan, error) {
	if h.planErr != nil {
		return nil, h.planErr
	}
	p := &engine.Plan{}
	if h.problem {
		p.Problems = []engine.Problem{{Address: "file.x", Message: "decide"}}
	}
	if h.forgot {
		p.Forgotten = []string{"file.old"}
	} else if !h.done {
		for _, r := range g.Resources {
			p.Changes = append(p.Changes, engine.Change{Action: engine.Create, Address: r.Address()})
		}
	}
	return p, nil
}

func (h *host) Apply(ctx context.Context, g *graph.Graph, approved *engine.Plan, onEvent func(engine.Event)) (*engine.Plan, error) {
	h.applies.Add(1)
	if now, err := h.Plan(ctx, g); err != nil || !reflect.DeepEqual(now, approved) {
		return nil, errors.New("not the plan of this host")
	}
	for _, c := range approved.Changes {
		onEvent(engine.Event{Kind: "start", Address: c.Address})
	}
	for i := range h.logs {
		onEvent(engine.Event{Kind: "log", Message: strconv.Itoa(i)})
	}
	if h.apply != nil {
		return approved, h.apply(ctx)
	}
	return approved, nil
}

func (h *host) Close() error {
	h.closed.Add(1)
	return nil
}

// run opens a run over fake hosts named a, b and so on, with one config of a
// file each.
func run(t *testing.T, n int, o Options) (*Run, []*host) {
	t.Helper()
	write(t, map[string]string{"base/main.hcl": "file \"x\" { path = \"/x\" }"})
	var src strings.Builder
	for i := range n {
		fmt.Fprintf(&src, "host %q {\n config = [\"./base\"]\n}\n", string(rune('a'+i)))
	}
	f := loaded(t, src.String())
	r, fakes := Open(f.Hosts, o), []*host{}
	byHost := map[*Host]*host{}
	for _, h := range f.Hosts {
		fake := &host{name: h.Name}
		fakes, byHost[h] = append(fakes, fake), fake
	}
	r.open = func(h *Host) (target.Target, error) { return byHost[h], nil }
	return r, fakes
}

// states says how each host ended: applied, its error, or planned.
func states(results []*Result) string {
	var out []string
	for _, res := range results {
		state := "planned"
		switch {
		case res.Applied && res.Err != nil:
			state = "both"
		case res.Applied:
			state = "applied"
		case res.Err != nil:
			state = res.Err.Error()
		}
		out = append(out, res.Host.Name+": "+state)
	}
	return strings.Join(out, ", ")
}

func ignoreEvent(*Host, engine.Event) {}
func ignoreDone(*Result)              {}

func TestEach(t *testing.T) {
	// The limit is reached, or the first would wait for ever, and not passed.
	for _, c := range []struct{ n, parallel, want int }{{10, 3, 3}, {2, 10, 2}, {3, 0, 1}, {0, 5, 0}} {
		var now, most atomic.Int32
		var reached sync.Once
		all := make(chan struct{})
		started := each(t.Context(), c.n, c.parallel, func(int) {
			at := now.Add(1)
			defer now.Add(-1)
			for m := most.Load(); at > m && !most.CompareAndSwap(m, at); m = most.Load() {
			}
			if int(at) == c.want {
				reached.Do(func() { close(all) })
			}
			<-all
		})
		if started != c.n || int(most.Load()) != c.want {
			t.Errorf("%+v: %d started, %d at once", c, started, most.Load())
		}
	}
	var order []int
	ctx, cancel := context.WithCancel(t.Context())
	started := each(ctx, 5, 1, func(i int) {
		if order = append(order, i); i == 2 {
			cancel()
		}
	})
	if started != 3 || !slices.Equal(order, []int{0, 1, 2}) {
		t.Errorf("%d started: %v", started, order)
	}
}

func TestApply(t *testing.T) {
	for _, c := range []struct {
		keepGoing bool
		want      string
	}{
		{false, "a: applied, b: it failed, c: not started, d: not started"},
		{true, "a: applied, b: it failed, c: applied, d: applied"},
	} {
		r, hosts := run(t, 4, Options{Parallel: 1, KeepGoing: c.keepGoing})
		hosts[1].apply = func(context.Context) error { return errFailed }
		if got := states(r.Plan(t.Context())); got != "a: planned, b: planned, c: planned, d: planned" {
			t.Fatal(got)
		}
		var log []string
		got := states(r.Apply(t.Context(),
			func(h *Host, ev engine.Event) { log = append(log, h.Name+" "+ev.Kind+" "+ev.Address) },
			func(res *Result) { log = append(log, fmt.Sprintf("%s %v", res.Host.Name, res.Applied)) }))
		if got != c.want {
			t.Errorf("keep going %v: %s, want %s", c.keepGoing, got, c.want)
		}
		if want := []string{"a start file.x", "a true", "b start file.x", "b false"}; !slices.Equal(log[:4], want) || len(log) != map[bool]int{false: 4, true: 8}[c.keepGoing] {
			t.Errorf("keep going %v: %q", c.keepGoing, log)
		}
		r.Close()
		for _, h := range hosts {
			if h.closed.Load() != 1 || h.facts.Load() != 1 {
				t.Errorf("%s: closed %d times, facts %d times", h.name, h.closed.Load(), h.facts.Load())
			}
		}
	}
}

// The callbacks of an apply need no lock: they run one at a time, for all hosts
// together, and the events of each host in their order.
func TestCallbacksTakeTurns(t *testing.T) {
	const n, logs = 4, 10
	r, hosts := run(t, n, Options{Parallel: n})
	for _, h := range hosts {
		h.logs = logs
	}
	r.Plan(t.Context())
	var running atomic.Int32
	seen := map[string][]string{} // without a lock, for the race detector
	add := func(h *Host, what string) {
		if running.Add(1) != 1 {
			t.Errorf("%s of %s runs next to another callback", what, h.Name)
		}
		defer running.Add(-1)
		time.Sleep(time.Millisecond)
		seen[h.Name] = append(seen[h.Name], what)
	}
	r.Apply(t.Context(),
		func(h *Host, ev engine.Event) { add(h, ev.Kind+ev.Message) },
		func(res *Result) { add(res.Host, "end") })
	want := []string{"start"}
	for i := range logs {
		want = append(want, "log"+strconv.Itoa(i))
	}
	want = append(want, "end")
	for _, h := range hosts {
		if !slices.Equal(seen[h.name], want) {
			t.Errorf("%s: %q, want %q", h.name, seen[h.name], want)
		}
	}
}

// Hosts that already run finish when another fails, and the rest are not
// started.
func TestRunningHostsFinish(t *testing.T) {
	r, hosts := run(t, 4, Options{Parallel: 2})
	running, failed := make(chan struct{}), make(chan struct{})
	hosts[0].apply = func(context.Context) error { <-running; return errFailed }
	hosts[1].apply = func(ctx context.Context) error { close(running); <-failed; return ctx.Err() }
	r.Plan(t.Context())
	got := states(r.Apply(t.Context(), ignoreEvent, func(res *Result) {
		if res.Host.Name == "a" {
			close(failed)
		}
	}))
	if got != "a: it failed, b: applied, c: not started, d: not started" {
		t.Error(got)
	}
}

func TestCancel(t *testing.T) {
	errStop := errors.New("stop now")
	r, hosts := run(t, 4, Options{Parallel: 2, KeepGoing: true})
	ctx, cancel := context.WithCancelCause(t.Context())
	var running sync.WaitGroup
	running.Add(2)
	for _, h := range hosts {
		h.apply = func(ctx context.Context) error {
			running.Done()
			<-ctx.Done()
			return fmt.Errorf("%w: stopped before file.x", context.Cause(ctx))
		}
	}
	r.Plan(ctx)
	go func() { running.Wait(); cancel(errStop) }()
	results := r.Apply(ctx, ignoreEvent, ignoreDone)
	if got := states(results); got != "a: stop now: stopped before file.x, b: stop now: stopped before file.x, c: not started: stop now, d: not started: stop now" {
		t.Error(got)
	}
	if err := results[2].Err; !errors.Is(err, ErrNotStarted) || !errors.Is(err, errStop) {
		t.Error(err)
	}
	// Nor does a phase start any host once it has ended.
	r, hosts = run(t, 2, Options{Parallel: 2})
	if got := states(r.Plan(ctx)); got != "a: not started: stop now, b: not started: stop now" || hosts[0].facts.Load() != 0 {
		t.Error(got)
	}
}

// A host that fails to plan leaves the others going, and is still in what Apply
// returns.
func TestPlanFailures(t *testing.T) {
	r, hosts := run(t, 6, Options{Parallel: 1})
	r.results[2].Host.Values["nam"] = Value{}
	hosts[0].factsErr = fmt.Errorf("connect to a: %w", target.ErrUnreachable)
	hosts[1].problem = true
	hosts[3].done = true
	open := r.open
	r.open = func(h *Host) (target.Target, error) {
		if h.Name == "e" {
			return nil, errFailed
		}
		return open(h)
	}
	const failed = "a: connect to a: host unreachable, b: the plan has problems:\n\nfile.x: decide, c: the config has errors, d: planned, e: it failed, f: "
	results := r.Plan(t.Context())
	if got := states(results); got != failed+"planned" {
		t.Error(got)
	}
	if results[1].Plan == nil || !errors.Is(results[2].Err, ErrConfig) || !results[2].Diags.HasErrors() || results[2].Files["base/main.hcl"] == nil {
		t.Errorf("b has the plan %v, and c %v", results[1].Plan, results[2].Diags)
	}
	if got := states(r.Apply(t.Context(), ignoreEvent, ignoreDone)); got != failed+"applied" {
		t.Error(got)
	}
	for i, h := range hosts {
		if got := h.applies.Load(); (got == 1) != (i == 5) {
			t.Errorf("%s: applied %d times", h.name, got)
		}
	}
	r.Close()
	if hosts[0].closed.Load() != 1 || hosts[4].closed.Load() != 0 {
		t.Error("every target that was opened must be closed")
	}
}

func TestFacts(t *testing.T) {
	r, hosts := run(t, 2, Options{Parallel: 2})
	hosts[0].factsErr = errFailed
	results := r.Facts(t.Context())
	if got := states(results); got != "a: it failed, b: planned" || results[1].Facts.Hostname != "b" {
		t.Errorf("%s, facts %+v", got, results[1].Facts)
	}
}

// Hosts that share directories, a module, a provider and their facts are
// evaluated side by side: the race detector sees what they share.
func TestHostsShareNothing(t *testing.T) {
	const n = 8
	write(t, map[string]string{
		"tend-acme-schema.json": fmt.Sprintf(`{"protocol": %d, "name": "acme", "types": [{"name": "acme_thing", "doc": "", "attributes": [{"name": "name", "type": "string", "required": true, "doc": ""}]}]}`, provider.Protocol),
		"base/main.hcl": `provider "acme" { source = "github.com/acme/tend-acme" }
variable "names" { type = list(string) }
module "m" {
  source   = "../m"
  for_each = var.names
  name     = "${each.key}-${host.hostname}"
}
file "all" {
  path    = "/all"
  content = join(" ", concat(module.m[*].name, keys(fleet.hosts)))
}`,
		"m/main.hcl": `provider "acme" { source = "github.com/acme/tend-acme" }
variable "name" {}
acme_thing "x" { name = var.name }
output "name" { value = acme_thing.x.name }`,
	})
	var src strings.Builder
	src.WriteString("locals {\n vars = { names = [\"x\", \"y\"] }\n}\n")
	for i := range n {
		fmt.Fprintf(&src, "host %q {\n config = [\"./base\"]\n vars = local.vars\n}\n", string(rune('a'+i)))
	}
	release, err := provider.OpenRelease("acme", ".")
	if err != nil {
		t.Fatal(err)
	}
	r := Open(loaded(t, src.String()).Hosts, Options{Parallel: n, Providers: &provider.Releases{Overrides: map[string]*provider.Release{"acme": release}}})
	r.open = func(h *Host) (target.Target, error) { return &host{name: h.Name}, nil }
	for _, res := range r.Plan(t.Context()) {
		if res.Err != nil {
			t.Fatalf("%s: %v %v", res.Host.Name, res.Err, res.Diags)
		}
		last := res.graph.Resources[len(res.graph.Resources)-1]
		if want := fmt.Sprintf(`"x-%s y-%s a b c d e f g h"`, res.Host.Name, res.Host.Name); len(res.graph.Resources) != 3 || !strings.Contains(string(last.Spec), want) {
			t.Errorf("%s: %s, want %s", res.Host.Name, last.Spec, want)
		}
	}
}
