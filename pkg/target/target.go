// Package target runs plans and applies on a host: this machine, or a
// remote one reached over SSH or `docker exec`.
package target

import (
	"context"
	"fmt"
	"os"
	"runtime"

	"github.com/pimlicolabs/tendctl/pkg/engine"
	"github.com/pimlicolabs/tendctl/pkg/facts"
	"github.com/pimlicolabs/tendctl/pkg/graph"
	"github.com/pimlicolabs/tendctl/pkg/hostenv"
	"github.com/pimlicolabs/tendctl/pkg/provider"
	"github.com/pimlicolabs/tendctl/pkg/resource"
	"github.com/pimlicolabs/tendctl/pkg/resources"
	"github.com/pimlicolabs/tendctl/pkg/state"
)

// Target is a host that tend manages.
//
// A target is for one goroutine at a time. A plan, an apply and an import take
// the lock of the host, and fail at once while another run holds it.
//
// When a call's context ends, the run on the host stops: it interrupts the
// command it is at, changes nothing more, keeps in the state what it had done,
// and releases the lock. The call returns then, with an error that wraps
// context.Cause of its context and says how far the run came, or without one
// if the run was done by then.
type Target interface {
	// Facts gathers the host's facts, which configs evaluate against.
	Facts(ctx context.Context) (facts.Facts, error)
	// Plan returns what an apply would do. It changes nothing. A plan with
	// Problems cannot be applied.
	Plan(ctx context.Context, g *graph.Graph) (*engine.Plan, error)
	// Apply executes the plan for g. When approved is not nil, the host
	// must still produce that plan, or nothing is changed and the error is
	// engine.ErrPlanChanged. onEvent gets the events of the run one after
	// another, on the goroutine of the call; it may be nil.
	//
	// It returns the plan that it executed. With an error the plan can be
	// nil, also when one was made: a Remote returns none then, and a Local
	// returns the one that it made.
	Apply(ctx context.Context, g *graph.Graph, approved *engine.Plan, onEvent func(engine.Event)) (*engine.Plan, error)
	// Import makes what is on the host tend's own; see engine.Engine.Import.
	Import(ctx context.Context, g *graph.Graph, imp graph.Import) ([]engine.Imported, error)
	// Close ends the connection to the host, if there is one. It is the last
	// call on a target.
	Close() error
}

// Local manages the machine tend runs on. Managing system paths needs root.
//
// Plan, Apply and Import give this process the environment of a run
// (hostenv.Set). Facts does not: the config is read after it, and env() in it
// gives what the person who runs tend has set.
type Local struct {
	// StateDir defaults to state.DefaultDir.
	StateDir string
	// Providers finds the providers that graphs name.
	Providers Providers
	// Reveal is engine.Engine.Reveal.
	Reveal bool
}

// Providers are the releases of providers, by name.
type Providers map[string]*provider.Release

// Types gives the types of the provider called name. It is what
// config.Options.Providers takes.
func (p Providers) Types(name string) (resource.Registry, error) {
	if r := p[name]; r != nil {
		return r.Types()
	}
	return nil, fmt.Errorf("say where it is with --provider %s=<directory>", name)
}

// binaries returns the binaries of the providers g names, for a host.
func (p Providers) binaries(g *graph.Graph, goos, goarch string) ([]provider.Binary, error) {
	var out []provider.Binary
	for _, name := range g.Providers {
		r := p[name]
		if r == nil {
			return nil, fmt.Errorf("the config needs the provider %s, which was not given", name)
		}
		path, err := r.Binary(goos, goarch)
		if err != nil {
			return nil, err
		}
		bin, err := os.ReadFile(path)
		if err != nil {
			return nil, fmt.Errorf("provider %s: %w", name, err)
		}
		out = append(out, provider.Binary{Name: name, SHA256: provider.Sum(bin), Path: path})
	}
	return out, nil
}

func (l *Local) engine(g *graph.Graph, onEvent func(engine.Event)) (*engine.Engine, error) {
	dir := l.StateDir
	if dir == "" {
		dir = state.DefaultDir
	}
	bins, err := l.Providers.binaries(g, runtime.GOOS, runtime.GOARCH)
	if err == nil {
		err = hostenv.Set()
	}
	return &engine.Engine{Registry: resources.Registry(), Store: state.Store{Dir: dir}, OnEvent: onEvent, Providers: bins, Reveal: l.Reveal}, err
}

// Facts implements Target. It reads this machine as the user of this process.
func (l *Local) Facts(ctx context.Context) (facts.Facts, error) { return facts.Gather() }

// Plan implements Target.
func (l *Local) Plan(ctx context.Context, g *graph.Graph) (*engine.Plan, error) {
	e, err := l.engine(g, nil)
	if err != nil {
		return nil, err
	}
	return e.Plan(ctx, g)
}

// Apply implements Target. Next to an error it returns the plan that it made,
// if it came to make one.
func (l *Local) Apply(ctx context.Context, g *graph.Graph, approved *engine.Plan, onEvent func(engine.Event)) (*engine.Plan, error) {
	e, err := l.engine(g, onEvent)
	if err != nil {
		return nil, err
	}
	return e.Apply(ctx, g, approved)
}

// Import implements Target.
func (l *Local) Import(ctx context.Context, g *graph.Graph, imp graph.Import) ([]engine.Imported, error) {
	e, err := l.engine(g, nil)
	if err != nil {
		return nil, err
	}
	return e.Import(ctx, g, imp)
}

// Close implements Target. There is nothing to close.
func (l *Local) Close() error { return nil }
