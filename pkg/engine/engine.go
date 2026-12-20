package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/pimlicolabs/tendctl/pkg/graph"
	"github.com/pimlicolabs/tendctl/pkg/resource"
	"github.com/pimlicolabs/tendctl/pkg/state"
)

// ErrPlanChanged means the host changed between the plan that was approved
// and the apply.
var ErrPlanChanged = errors.New("the host changed since the plan was made; run plan again")

// Event reports apply progress.
type Event struct {
	// Kind is "start" or "done" for a change, or "log" for a message from a
	// resource.
	Kind    string `json:"kind"`
	Address string `json:"address,omitempty"`
	Action  Action `json:"action,omitempty"`
	Message string `json:"message,omitempty"`
}

// Engine plans and applies graphs on the host it runs on.
type Engine struct {
	Registry resource.Registry
	Store    state.Store
	// OnEvent receives progress; it may be nil.
	OnEvent func(Event)
}

func (e *Engine) emit(ev Event) {
	if e.OnEvent != nil {
		e.OnEvent(ev)
	}
}

func (e *Engine) newCtx(ctx context.Context, current *string) *resource.Ctx {
	return &resource.Ctx{
		Context:   ctx,
		BackupDir: e.Store.BackupDir(),
		DataDir:   e.Store.DataDir(),
		Log: func(msg string) {
			e.emit(Event{Kind: "log", Address: *current, Message: msg})
		},
	}
}

// Plan refreshes every resource and returns what an apply would do. It
// changes nothing.
func (e *Engine) Plan(ctx context.Context, g *graph.Graph) (*Plan, error) {
	unlock, err := e.Store.Lock()
	if err != nil {
		return nil, err
	}
	defer unlock()
	st, err := e.Store.Load()
	if err != nil {
		return nil, err
	}
	var current string
	pl, err := e.plan(e.newCtx(ctx, &current), g, st)
	if err != nil {
		return nil, err
	}
	return pl.plan, nil
}

// Apply plans again and executes the plan. When approved is not nil, the
// new plan must match it, or Apply changes nothing and returns
// ErrPlanChanged. What each resource changed in the state is committed
// after it, and Apply stops at the first error.
func (e *Engine) Apply(ctx context.Context, g *graph.Graph, approved *Plan) (*Plan, error) {
	unlock, err := e.Store.Lock()
	if err != nil {
		return nil, err
	}
	defer unlock()
	st, err := e.Store.Load()
	if err != nil {
		return nil, err
	}
	var current string
	c := e.newCtx(ctx, &current)
	pl, err := e.plan(c, g, st)
	if err != nil {
		return nil, err
	}
	if approved != nil && !samePlan(pl.plan, approved) {
		return pl.plan, fmt.Errorf("%w:\n  %s", ErrPlanChanged, strings.Join(planDifferences(approved, pl.plan), "\n  "))
	}

	// changed holds the resources whose change reached the host in this
	// run; they fire the triggers that list them.
	changed := map[string]bool{}
	remove := func(rec *state.Record) error {
		current = rec.Address
		a := pl.actions[recKey(rec)]
		e.emit(Event{Kind: "start", Address: rec.Address, Action: a})
		if err := e.deleteRecord(c, st, pl, rec); err != nil {
			return fmt.Errorf("%s: %w", rec.Address, err)
		}
		changed[rec.Address] = a == Delete
		e.emit(Event{Kind: "done", Address: rec.Address, Action: a})
		return nil
	}
	if touched := rehome(st, pl.items); len(touched) > 0 {
		if err := e.Store.Commit(st, touched...); err != nil {
			return pl.plan, err
		}
	}
	for _, rec := range pl.first {
		if err := remove(rec); err != nil {
			return pl.plan, err
		}
	}
	for _, it := range pl.items {
		addr := it.res.Address()
		current = addr
		if rec := it.deleteFirst; rec != nil {
			if err := remove(rec); err != nil {
				return pl.plan, err
			}
			current = addr
		}
		if it.change == nil {
			if err := e.refreshRecord(st, it); err != nil {
				return pl.plan, err
			}
			continue
		}
		e.emit(Event{Kind: "start", Address: addr, Action: it.change.Action})
		if err := e.applyItem(c, st, it, changed); err != nil {
			return pl.plan, fmt.Errorf("%s: %w", addr, err)
		}
		e.emit(Event{Kind: "done", Address: addr, Action: it.change.Action})
	}
	// Every change is in the journal: the whole state is written once, and
	// the journal emptied.
	if err := e.Store.Save(st); err != nil {
		return pl.plan, err
	}
	late := false
	for _, rec := range pl.late {
		if pl.deleted[rec] {
			continue
		}
		if err := remove(rec); err != nil {
			return pl.plan, err
		}
		late = true
	}
	if late {
		return pl.plan, e.Store.Save(st)
	}
	return pl.plan, nil
}

// deleteRecord deletes (or forgets) a resource and removes its record.
func (e *Engine) deleteRecord(c *resource.Ctx, st *state.State, pl *planned, rec *state.Record) error {
	action := pl.actions[recKey(rec)]
	if action == Delete {
		if err := e.Registry[rec.Type].Delete(c, rec); err != nil {
			return fmt.Errorf("delete %s: %w", rec.ID, err)
		}
	}
	if st.Resources[rec.Address] == rec {
		delete(st.Resources, rec.Address)
	}
	st.Deposed = slices.DeleteFunc(st.Deposed, func(r *state.Record) bool { return r == rec })
	pl.deleted[rec] = true
	if err := e.Store.Commit(st, rec.Address); err != nil {
		return err
	}
	// A forgotten resource's Delete, which would remove its backups, never
	// runs: its undo data is dropped with the record, as Own drops it, and
	// so are the backups it alone named (copies of originals, secrets too).
	if action == Forget {
		return removeUnusedBackups(e.Store.BackupDir(), st)
	}
	return nil
}

// applyItem executes one desired resource's change and records the result.
func (e *Engine) applyItem(c *resource.Ctx, st *state.State, it *item, changed map[string]bool) error {
	addr := it.res.Address()
	t, ch := it.typ, it.change
	old := st.Resources[addr]

	// A replaced record was deposed before anything ran (rehome): it is
	// kept until its delete runs, even across a crash.
	switch {
	case it.recreate:
		// Deleted by hand, or absent under a new spec, and created again:
		// it keeps its original ownership, its place in the order of
		// removal, and its undo data, which holds what was there before
		// tend; the new Create sees only what tend or others left.
		if _, _, err := t.Create(c, it.spec); err != nil {
			return err
		}
		if err := e.record(c, st, it, old.Ownership, old.Data, nil, old.Serial); err != nil {
			return err
		}
		changed[addr] = true
		return nil
	case ch.Action == Replace || ch.Action == Create:
		data, _, err := t.Create(c, it.spec)
		if err != nil {
			return err
		}
		// Ownership follows the plan: what existed when the plan was made
		// is adopted, and what an earlier resource in this run brought
		// into being, such as a unit a package installs, is owned.
		own := state.Owned
		if ch.Adopt {
			own = state.Adopted
		}
		if err := e.record(c, st, it, own, data, nil, st.Serial); err != nil {
			return err
		}
		changed[addr] = true
		return nil
	case ch.Action == Update:
		if err := t.Update(c, it.spec, old.Data); err != nil {
			return err
		}
		if err := e.record(c, st, it, old.Ownership, old.Data, old.Observed, old.Serial); err != nil {
			return err
		}
		changed[addr] = true
	case ch.Action == Move || ch.Action == Trigger:
		if err := e.refreshRecord(st, it); err != nil {
			return err
		}
	}

	// Update, Move and Trigger: fire the trigger action if a trigger
	// changed. Running it is a change that fires triggers in turn.
	for _, src := range ch.TriggeredBy {
		if changed[src] {
			changed[addr] = true
			return t.Trigger(c, it.spec)
		}
	}
	return nil
}

// record observes a resource after it was applied and saves its record,
// with serial as its place in the order of removal: the state's serial for
// a resource tend just created or adopted. For attributes whose manual
// changes are ignored, the previous observation is kept unless the config
// changed them, so they stay ignored.
func (e *Engine) record(c *resource.Ctx, st *state.State, it *item, own state.Ownership, data []byte, prev map[string]any, serial int) error {
	live, ok, err := it.typ.Read(c, it.spec)
	if err != nil {
		return fmt.Errorf("read after apply: %w", err)
	}
	if !ok {
		return fmt.Errorf("%s does not exist after apply", it.id)
	}
	if prev != nil {
		for attr, v := range prev {
			changedByConfig := false
			for _, d := range it.change.Diff {
				if d.Attr == attr {
					changedByConfig = true
				}
			}
			if it.res.Lifecycle.Ignores(attr) && !changedByConfig {
				live[attr] = v
			}
		}
	}
	st.Resources[it.res.Address()] = &state.Record{
		Address:   it.res.Address(),
		Type:      it.res.Type,
		ID:        it.id,
		Ownership: own,
		Spec:      it.res.Spec,
		Observed:  live,
		Data:      data,
		DependsOn: deps(it.res),
		Triggers:  it.res.Triggers,
		Lifecycle: it.res.Lifecycle,
		Serial:    serial,
	}
	return e.Store.Commit(st, it.res.Address())
}

// refreshRecord takes a resource's new spec, dependencies and lifecycle
// into its record, and its live state as observed by the plan: the host
// matches the config, so a manual change that made it match is accepted.
// Attributes whose manual changes are ignored keep their recorded value, so
// they stay ignored. A record this changes is committed, as a changed
// resource's is: a lifecycle such as prevent_destroy or on_remove =
// "forget" holds even when a later resource fails.
func (e *Engine) refreshRecord(st *state.State, it *item) error {
	rec := st.Resources[it.res.Address()]
	before, err := json.Marshal(rec)
	if err != nil {
		return fmt.Errorf("encode state: %w", err)
	}
	rec.Spec, rec.DependsOn, rec.Triggers, rec.Lifecycle = it.res.Spec, deps(it.res), it.res.Triggers, it.res.Lifecycle
	observed := map[string]any{}
	for attr, v := range it.live {
		observed[attr] = v
		if old, ok := rec.Observed[attr]; ok && it.res.Lifecycle.Ignores(attr) {
			observed[attr] = old
		}
	}
	rec.Observed = observed
	after, err := json.Marshal(rec)
	if err != nil {
		return fmt.Errorf("encode state: %w", err)
	}
	if bytes.Equal(before, after) {
		return nil
	}
	return e.Store.Commit(st, rec.Address)
}

// rehome gives every item the record it goes on with before anything runs,
// and returns the addresses it changed. A record whose identity left an
// address still in the config is deposed there, so it is kept until its
// removal runs, even across a crash; one another item goes on with moves
// to that item's address.
func rehome(st *state.State, items []*item) []string {
	var touched []string
	kept := map[*state.Record]bool{}
	for _, it := range items {
		if it.continues() {
			kept[it.rec] = true
		}
	}
	for _, it := range items {
		addr := it.res.Address()
		if rec := st.Resources[addr]; rec != nil && !(rec == it.rec && it.continues()) {
			delete(st.Resources, addr)
			if !kept[rec] {
				st.Deposed = append(st.Deposed, rec)
			}
			touched = append(touched, addr)
		}
	}
	for _, it := range items {
		addr := it.res.Address()
		rec := it.rec
		if !it.continues() || st.Resources[addr] == rec {
			continue
		}
		if st.Resources[rec.Address] == rec {
			delete(st.Resources, rec.Address)
			touched = append(touched, rec.Address)
		}
		st.Deposed = slices.DeleteFunc(st.Deposed, func(r *state.Record) bool { return r == rec })
		rec.Address = addr
		st.Resources[addr] = rec
		touched = append(touched, addr)
	}
	return touched
}

// deps lists everything a resource must be deleted before.
func deps(r graph.Resource) []string {
	return append(append([]string{}, r.DependsOn...), r.Triggers...)
}
