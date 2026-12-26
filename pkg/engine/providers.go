package engine

import (
	"cmp"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"runtime"
	"slices"

	"github.com/pimlicolabs/tendctl/pkg/graph"
	"github.com/pimlicolabs/tendctl/pkg/provider"
	"github.com/pimlicolabs/tendctl/pkg/state"
)

func (e *Engine) providerHost() provider.Host {
	return provider.Host{Dir: filepath.Join(e.Store.Dir, "providers"), DataDir: e.Store.DataDir()}
}

// withProviders starts the providers a run needs and returns e with their
// types, and a function that ends them. Those are the graph's providers and,
// for a record whose type the config has no provider for any more, the one
// that last applied it, which the host kept: so a provider can leave the
// config together with its resources. Types that do not work on this system are
// set apart (elsewhere).
//
// It fails for a record whose type is nowhere, such as one of a newer tend, so
// every record of a run has its type. Without it tend can neither delete the
// resource nor forget it: a removal beside it could not know what to leave.
//
// The caller holds the lock.
func (e *Engine) withProviders(g *graph.Graph, st *state.State) (_ *Engine, end func(), err error) {
	host := e.providerHost()
	with := *e
	with.Registry = maps.Clone(e.Registry)
	var running []*provider.Process
	stop := func() {
		for _, p := range running {
			p.Close()
		}
	}
	defer func() {
		if err != nil {
			stop()
		}
	}()
	start := func(sum string) error {
		p, err := host.Start(sum)
		if err != nil {
			return err
		}
		running = append(running, p)
		p.HideOutput = e.hidesOutputOf(p.Types(), g, st)
		for name, t := range p.Types() {
			if with.Registry[name] == nil {
				with.Registry[name] = t
			}
		}
		return nil
	}
	for _, b := range e.Providers {
		err := host.Install(b)
		if err == nil {
			err = start(b.SHA256)
		}
		if err != nil {
			return nil, nil, fmt.Errorf("provider %s: %w", b.Name, err)
		}
	}
	recs := allRecords(st)
	slices.SortStableFunc(recs, func(a, b *state.Record) int { return cmp.Compare(b.Serial, a.Serial) })
	for _, rec := range append(recs, st.Forgotten...) {
		if with.Registry[rec.Type] != nil {
			continue
		}
		if rec.Provider == "" {
			return nil, nil, fmt.Errorf("%s: this tend has no resource type %s, so it can neither manage the resource nor delete or forget it\nUse the tend that last applied here, or a newer one. To go on with this one, remove the resource with that one first", rec.Address, rec.Type)
		}
		err := start(rec.Provider)
		if err == nil && with.Registry[rec.Type] == nil {
			err = errors.New("it does not have that type")
		}
		if err != nil {
			return nil, nil, fmt.Errorf("%s: the provider that last applied it: %w\nDeclare its provider in the config again: then that one is used", rec.Address, err)
		}
	}
	with.setApart(runtime.GOOS)
	return &with, stop, nil
}

// pruneProviders deletes the provider binaries no record needs.
func (e *Engine) pruneProviders(st *state.State) error {
	needed := map[string]bool{}
	for _, rec := range allRecords(st) {
		needed[rec.Provider] = true
	}
	return e.providerHost().Prune(needed)
}
