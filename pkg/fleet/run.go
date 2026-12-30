package fleet

import (
	"context"
	"errors"
	"fmt"
	"sync"

	"github.com/hashicorp/hcl/v2"

	"github.com/pimlicolabs/tendctl/pkg/engine"
	"github.com/pimlicolabs/tendctl/pkg/facts"
	"github.com/pimlicolabs/tendctl/pkg/graph"
	"github.com/pimlicolabs/tendctl/pkg/provider"
	"github.com/pimlicolabs/tendctl/pkg/target"
)

// Options says how the hosts of a run are reached, and how many at a time.
type Options struct {
	Binary target.AgentBinary
	// State selects the same state name on each host. Empty means "default".
	State string
	// Providers finds the providers that the configs declare.
	Providers *provider.Releases
	// SSHOptions are extra ssh options for every host that ssh reaches. They
	// come after those of the fleet file, and paths in them start there too.
	SSHOptions []string
	// SudoPassword is for a host that ssh reaches and that has none of its own.
	SudoPassword string
	// Parallel is how many hosts are worked on at a time, at least one.
	Parallel int
	// KeepGoing makes Apply start the remaining hosts also after one failed.
	KeepGoing bool
	// Reveal is target.Remote's.
	Reveal bool
}

// Result is how far a run came with one host.
type Result struct {
	Host  *Host
	Facts facts.Facts
	// Diags are the errors and warnings of its config, and Files the parsed
	// sources, for printing them with context.
	Diags hcl.Diagnostics
	Files map[string]*hcl.File
	Plan  *engine.Plan
	// Applied is set once Plan is applied.
	Applied bool
	Err     error

	target target.Target
	graph  *graph.Graph
}

// ErrConfig means that a host's config has errors. Result.Diags has them.
var ErrConfig = errors.New("the config has errors")

// ErrNotStarted means that the run ended before it came to the host.
var ErrNotStarted = errors.New("not started")

// Run works on hosts side by side. Each phase, a method, updates one Result for
// each host and returns all of them, in the order of the hosts: a host that
// failed to plan is still in what Apply returns. When a phase's context ends,
// each host stops as target.Target says, and no further one is started.
type Run struct {
	options Options
	results []*Result
	// open is Host.Target. Unit tests replace it.
	open func(*Host) (target.Target, error)
	// events serializes the callbacks of Apply.
	events sync.Mutex
}

// Open returns a run over hosts. It connects to none of them yet.
func Open(hosts []*Host, o Options) *Run {
	r := &Run{options: o, open: func(h *Host) (target.Target, error) { return h.Target(o) }}
	for _, h := range hosts {
		r.results = append(r.results, &Result{Host: h})
	}
	return r
}

// Facts gathers the facts of every host.
func (r *Run) Facts(ctx context.Context) []*Result {
	r.visit(ctx, r.results, func(res *Result, _ func()) { res.Err = r.hide(res, r.facts(ctx, res)) })
	return r.results
}

// Plan plans every host.
func (r *Run) Plan(ctx context.Context) []*Result {
	r.visit(ctx, r.results, func(res *Result, _ func()) { res.Err = r.hide(res, r.plan(ctx, res)) })
	return r.results
}

// Apply applies the plans that have something to do, each if its host still
// produces it, and leaves the other results as they are. After a host has
// failed it starts no further one, unless the run keeps going. It calls onEvent
// and onDone, which is called for each host that was started, one at a time.
// Neither may be nil.
func (r *Run) Apply(ctx context.Context, onEvent func(*Host, engine.Event), onDone func(*Result)) []*Result {
	var todo []*Result
	for _, res := range r.results {
		if res.Err == nil && res.Plan != nil && !res.Plan.Done() {
			todo = append(todo, res)
		}
	}
	r.visit(ctx, todo, func(res *Result, stop func()) {
		_, res.Err = res.target.Apply(ctx, res.graph, res.Plan, func(ev engine.Event) {
			r.events.Lock()
			defer r.events.Unlock()
			onEvent(res.Host, ev)
		})
		res.Err = r.hide(res, res.Err)
		res.Applied = res.Err == nil
		if !res.Applied && !r.options.KeepGoing {
			stop() // before onDone tells anyone
		}
		r.events.Lock()
		defer r.events.Unlock()
		onDone(res)
	})
	return r.results
}

// Close closes the connections to all hosts.
func (r *Run) Close() {
	each(context.Background(), len(r.results), r.options.Parallel, func(i int) {
		if t := r.results[i].target; t != nil {
			t.Close()
		}
	})
}

// visit runs do for results as each does, until ctx ends or do calls stop, and
// marks those it did not start.
func (r *Run) visit(ctx context.Context, results []*Result, do func(res *Result, stop func())) {
	starting, stop := context.WithCancel(ctx)
	defer stop()
	started := each(starting, len(results), r.options.Parallel, func(i int) { do(results[i], stop) })
	for _, res := range results[started:] {
		res.Err = ErrNotStarted
		if ctx.Err() != nil {
			res.Err = fmt.Errorf("%w: %w", ErrNotStarted, context.Cause(ctx))
		}
	}
}

// hide is Host.Hide, unless the person running tend asked to see everything.
func (r *Run) hide(res *Result, err error) error {
	if r.options.Reveal {
		return err
	}
	return res.Host.Hide(err)
}

func (r *Run) facts(ctx context.Context, res *Result) (err error) {
	if res.target == nil {
		if res.target, err = r.open(res.Host); err != nil {
			return err
		}
	}
	res.Facts, err = res.target.Facts(ctx)
	return err
}

// config connects to the host of res and evaluates its config.
func (r *Run) config(ctx context.Context, res *Result) error {
	if err := r.facts(ctx, res); err != nil {
		return err
	}
	c, diags := res.Host.Config(&res.Facts, r.options.Providers.Types(ctx))
	res.Diags, res.Files, res.graph = diags, c.Files, c.Graph
	if diags.HasErrors() {
		return ErrConfig
	}
	return nil
}

func (r *Run) plan(ctx context.Context, res *Result) error {
	err := r.config(ctx, res)
	if err != nil {
		return err
	}
	if res.Plan, err = res.target.Plan(ctx, res.graph); err != nil {
		return err
	}
	return res.Plan.Err()
}

// each runs do for 0..n-1 in order, at most parallel at once, until ctx ends,
// and returns how many it started. It waits for those.
func each(ctx context.Context, n, parallel int, do func(i int)) int {
	var mu sync.Mutex
	next := 0
	take := func() (int, bool) {
		mu.Lock()
		defer mu.Unlock()
		if next == n || ctx.Err() != nil {
			return 0, false
		}
		next++
		return next - 1, true
	}
	var workers sync.WaitGroup
	for range min(max(parallel, 1), n) {
		workers.Go(func() {
			for i, ok := take(); ok; i, ok = take() {
				do(i)
			}
		})
	}
	workers.Wait()
	return next
}
