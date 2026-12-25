package engine

import (
	"cmp"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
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
// config together with its resources.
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
		if rec.Provider == "" || with.Registry[rec.Type] != nil {
			continue
		}
		err := start(rec.Provider)
		if err == nil && with.Registry[rec.Type] == nil {
			err = errors.New("it does not have that type")
		}
		if err != nil {
			return nil, nil, fmt.Errorf("%s: the provider that last applied it: %w\nDeclare its provider in the config again: then that one is used", rec.Address, err)
		}
	}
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
