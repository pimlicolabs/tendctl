package engine

import (
	"encoding/json"
	"maps"
	"reflect"
	"slices"
	"strings"

	"github.com/pimlicolabs/tendctl/pkg/graph"
	"github.com/pimlicolabs/tendctl/pkg/resource"
	"github.com/pimlicolabs/tendctl/pkg/state"
)

// identity is what a resource at addr is known by: its ID, or its address for a
// type of which nothing on the host says which one it is
// (resource.KnownByAddress).
func identity(t *resource.Type, addr string, spec any) string {
	if t.KnownByAddress() {
		return addr
	}
	return t.ID(spec)
}

// knowByAddress gives the records of resource.KnownByAddress types the identity
// that their resource has in the graph. That is their address, also for a record
// of a tend that knew an exec by the text of its check. One whose address left the
// graph goes on with a resource that is new there and has its ID: it was renamed.
// Of several, the one that is the same in every attribute is meant.
func (e *Engine) knowByAddress(g *graph.Graph, st *state.State) {
	byAddress := func(typ string) bool {
		t, ok := e.Registry[typ]
		return ok && t.KnownByAddress()
	}
	for _, rec := range append(allRecords(st), st.Forgotten...) {
		if byAddress(rec.Type) {
			rec.ID = rec.Address
		}
	}
	recorded := map[string]bool{} // the addresses that have a record
	for _, rec := range allRecords(st) {
		recorded[rec.Address] = true
	}
	for _, to := range slices.Sorted(maps.Keys(st.Due)) {
		if typ, _, _ := strings.Cut(to, " "); byAddress(typ) {
			moveDue(st, to, typ, st.Due[to].Address)
		}
	}
	inGraph := map[string]bool{}
	for _, r := range g.Resources {
		inGraph[r.Address()] = true
	}
	renamed := map[*state.Record]bool{}
	for _, whole := range []bool{true, false} {
		for _, r := range g.Resources {
			addr := r.Address()
			if !byAddress(r.Type) || recorded[addr] {
				continue
			}
			t := e.Registry[r.Type]
			spec, err := t.Decode(r.Spec)
			if err != nil {
				continue // which fails the plan
			}
			for _, rec := range allRecords(st) {
				if rec.Type != r.Type || inGraph[rec.Address] || renamed[rec] {
					continue
				}
				was, err := t.Decode(rec.Spec)
				if err != nil || t.ID(was) != t.ID(spec) || whole && !reflect.DeepEqual(was, spec) {
					continue
				}
				moveDue(st, rec.Type+" "+rec.ID, rec.Type, addr)
				rec.ID, renamed[rec], recorded[addr] = addr, true, true
				break
			}
		}
	}
}

// moveDue gives what the state has under the key to, if anything, to the resource
// of the type that is known by addr.
func moveDue(st *state.State, to, typ, addr string) {
	due := st.Due[to]
	if key := typ + " " + addr; due != nil && key != to {
		for _, src := range slices.Sorted(maps.Keys(due.By)) {
			st.Owe(key, addr, src, due.By[src])
		}
		st.Settle(to)
	}
}

// undoneBefore reports whether a resource that leaves the config is, by its ID, what
// the config changed the item to: it is undone first, so the item is to be made
// again although it is there when the plan is made.
func undoneBefore(it *item, removals map[*state.Record]Change) bool {
	for rec, ch := range removals {
		if rec.Type != it.res.Type || ch.Action != Delete || ch.Setting {
			continue
		}
		if was, err := it.typ.Decode(rec.Spec); err == nil && it.typ.ID(was) == it.typ.ID(it.spec) {
			return true
		}
	}
	return false
}

// specChange returns the attributes that the config changed since the last apply,
// or all that it sets when there was none, for a resource.KnownByAddress type: a
// plan has nothing else that says what such a resource is.
func specChange(it *item) []FieldDiff {
	if !it.typ.KnownByAddress() {
		return nil
	}
	attrs := func(spec any) (m map[string]any) {
		raw, _ := json.Marshal(spec)
		json.Unmarshal(raw, &m)
		return m
	}
	var was map[string]any
	if it.rec != nil {
		old, err := it.typ.Decode(it.rec.Spec)
		if err != nil {
			return nil
		}
		was = attrs(old)
	}
	return diff(was, attrs(it.spec), nil)
}
