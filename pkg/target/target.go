// Package target runs plans and applies on a host: this machine, or a
// remote one reached over SSH or `docker exec`.
package target

import (
	"context"

	"github.com/pimlicolabs/tendctl/pkg/engine"
	"github.com/pimlicolabs/tendctl/pkg/facts"
	"github.com/pimlicolabs/tendctl/pkg/graph"
	"github.com/pimlicolabs/tendctl/pkg/resources"
	"github.com/pimlicolabs/tendctl/pkg/state"
)

// Target is a host that tend manages.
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
	// engine.ErrPlanChanged.
	Apply(ctx context.Context, g *graph.Graph, approved *engine.Plan, onEvent func(engine.Event)) (*engine.Plan, error)
	// Import makes what is on the host tend's own; see engine.Engine.Import.
	Import(ctx context.Context, g *graph.Graph, imp graph.Import) ([]engine.Imported, error)
	Close() error
}

// Local manages the machine tend runs on. Managing system paths needs root.
type Local struct {
	// StateDir defaults to state.DefaultDir.
	StateDir string
}

func (l *Local) engine(onEvent func(engine.Event)) *engine.Engine {
	dir := l.StateDir
	if dir == "" {
		dir = state.DefaultDir
	}
	return &engine.Engine{Registry: resources.Registry(), Store: state.Store{Dir: dir}, OnEvent: onEvent}
}

func (l *Local) Facts(ctx context.Context) (facts.Facts, error) { return facts.Gather() }

func (l *Local) Plan(ctx context.Context, g *graph.Graph) (*engine.Plan, error) {
	return l.engine(nil).Plan(ctx, g)
}

func (l *Local) Apply(ctx context.Context, g *graph.Graph, approved *engine.Plan, onEvent func(engine.Event)) (*engine.Plan, error) {
	return l.engine(onEvent).Apply(ctx, g, approved)
}

func (l *Local) Import(ctx context.Context, g *graph.Graph, imp graph.Import) ([]engine.Imported, error) {
	return l.engine(nil).Import(ctx, g, imp)
}

func (l *Local) Close() error { return nil }
