package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"

	"github.com/pimlicolabs/tendctl/pkg/graph"
	"github.com/pimlicolabs/tendctl/pkg/provider"
	"github.com/pimlicolabs/tendctl/pkg/resource"
	"github.com/pimlicolabs/tendctl/pkg/secret"
	"github.com/pimlicolabs/tendctl/pkg/state"
)

// ErrPlanChanged means the host changed between the plan that was approved
// and the apply.
var ErrPlanChanged = errors.New("the host changed since the plan was made; run plan again")

// ErrUndecided means the plan has problems only the config can settle, such
// as what happens to an adopted resource it no longer has, or a removal that
// cannot go ahead.
var ErrUndecided = errors.New("the plan needs decisions")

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
	// Providers are the providers of the graph's resources (graph.Providers).
	Providers []provider.Binary
	// OnEvent receives progress; it may be nil.
	OnEvent func(Event)
	// Reveal makes Plan give Plan.Clear as well.
	Reveal bool

	// texts are the sensitive ones of a run, which nothing it says has.
	texts *secret.Texts
}

func (e *Engine) emit(ev Event) {
	if e.OnEvent != nil {
		ev.Message = e.texts.Hide(ev.Message)
		e.OnEvent(ev)
	}
}

func (e *Engine) newCtx(ctx context.Context, current *string) *resource.Ctx {
	return &resource.Ctx{
		Context: resource.WithInterrupt(ctx),
		DataDir: e.Store.DataDir(),
		Log: func(msg string) {
			e.emit(Event{Kind: "log", Address: *current, Message: msg})
		},
	}
}

// stopped returns the error of a run whose context has ended, or nil: what
// ended it, then how far the run came.
func stopped(ctx context.Context, format string, args ...any) error {
	if ctx.Err() == nil {
		return nil
	}
	return fmt.Errorf("%w: %w", context.Cause(ctx), fmt.Errorf(format, args...))
}

// Plan refreshes every resource and returns what an apply would do. It
// changes nothing. A plan with Problems cannot be applied; see Plan.Err.
func (e *Engine) Plan(ctx context.Context, g *graph.Graph) (_ *Plan, err error) {
	unlock, err := e.Store.Lock()
	if err != nil {
		return nil, err
	}
	defer unlock()
	st, err := e.Store.Load()
	if err != nil {
		return nil, err
	}
	e, end, err := e.withProviders(st)
	if err != nil {
		return nil, err
	}
	defer end()
	e.texts = secretTexts(g, st)
	defer func() { err = e.texts.Error(err) }()
	var current string
	pl, err := e.plan(e.newCtx(ctx, &current), g, st)
	if err == nil && e.Reveal {
		c := e.newCtx(ctx, &current)
		c.Reveal = true
		var clear *planned
		if clear, err = e.plan(c, g, st); err == nil {
			pl.plan.Clear = clear.plan
		}
	}
	// Also without an error: a type can take a command that was stopped for
	// one that found nothing.
	if err := stopped(ctx, "nothing was changed"); err != nil {
		return nil, err
	}
	if err != nil {
		return nil, err
	}
	return pl.plan, nil
}

// Apply plans again and executes the plan. When approved is not nil, the
// new plan must match it, or Apply changes nothing and returns
// ErrPlanChanged; with Problems in the plan it changes nothing either, and
// returns ErrUndecided. What each resource changed in the state is committed
// after it, and Apply stops at the first error.
//
// When ctx ends, Apply interrupts the resource it is at, or stops before the
// next one, and returns an error that wraps context.Cause(ctx). What it had
// finished by then is in the state.
func (e *Engine) Apply(ctx context.Context, g *graph.Graph, approved *Plan) (_ *Plan, err error) {
	unlock, err := e.Store.Lock()
	if err != nil {
		return nil, err
	}
	defer unlock()
	st, err := e.Store.Load()
	if err != nil {
		return nil, err
	}
	e, end, err := e.withProviders(st)
	if err != nil {
		return nil, err
	}
	defer end()
	e.texts = secretTexts(g, st)
	defer func() { err = e.texts.Error(err) }()
	var current string
	c := e.newCtx(ctx, &current)
	pl, err := e.plan(c, g, st)
	if err := stopped(ctx, "nothing was changed"); err != nil {
		return nil, err
	}
	if err != nil {
		return nil, err
	}
	if err := pl.plan.Err(); err != nil {
		return pl.plan, err
	}
	if approved != nil && !samePlan(pl.plan, approved) {
		return pl.plan, fmt.Errorf("%w:\n  %s", ErrPlanChanged, strings.Join(planDifferences(approved, pl.plan), "\n  "))
	}

	// changed holds the resources whose change reached the host in this
	// run; they fire the triggers that list them.
	changed := map[string]bool{}
	before := func(addr string) error {
		return stopped(ctx, "stopped before %s; what came before it is done and recorded", addr)
	}
	// failed is err of the resource at addr, which the end of ctx explains
	// when it came first.
	failed := func(addr string, err error) error {
		if stop := stopped(ctx, "stopped in the middle of %s, which can be half done: %w", addr, err); stop != nil {
			return stop
		}
		return fmt.Errorf("%s: %w", addr, err)
	}
	remove := func(rec *state.Record) error {
		current = rec.Address
		if err := before(rec.Address); err != nil {
			return err
		}
		if it := pl.clears[rec]; it != nil {
			// The resource is made anew after this: it keeps nothing of
			// what its old record deletes, which would then look adopted.
			key := it.res.Type + " " + it.id
			delete(c.Declared, key)
			c.Replacement = it.spec
			defer func() { c.Declared[key], c.Replacement = it.spec, nil }()
		}
		a := pl.actions[recKey(rec)]
		e.emit(Event{Kind: "start", Address: rec.Address, Action: a})
		if err := e.deleteRecord(c, st, pl, rec); err != nil {
			return failed(rec.Address, err)
		}
		// A replaced record can be forgotten after its replacement was made.
		changed[rec.Address] = changed[rec.Address] || a == Delete
		e.emit(Event{Kind: "done", Address: rec.Address, Action: a})
		return nil
	}
	if touched := append(rehome(st, pl.items), takeLifecycles(st, g, pl.items)...); len(touched) > 0 {
		if err := e.Store.Commit(st, touched...); err != nil {
			return pl.plan, err
		}
	}
	// batch holds the items that were made in one go with the one Apply is
	// at, and have no record yet: that one, then those whose turn is still to
	// come. made says that all of them were.
	var batch []*item
	made := false
	// unplanned holds the resources that recheck gave a change.
	unplanned := changes{}
	// stop is err, once what is there of the batch is recorded.
	stop := func(err error) error {
		if _, kerr := e.keep(c, st, batch); kerr != nil {
			return errors.Join(err, kerr)
		}
		return err
	}
	for i, it := range pl.items {
		for _, rec := range pl.steps[i] {
			if err := remove(rec); err != nil {
				return pl.plan, err
			}
		}
		addr := it.res.Address()
		current = addr
		if back, err := e.recheck(c, pl, it, changed); err != nil {
			return pl.plan, stop(failed(addr, err))
		} else if back {
			unplanned.add(addr)
		}
		it.fire(unplanned, nil)
		if it.change == nil {
			if err := e.refreshRecord(st, it); err != nil {
				return pl.plan, stop(err)
			}
			continue
		}
		batched := len(batch) > 0
		// What a batch made is there: its own Create only finishes it.
		if !batched || !made {
			if err := before(addr); err != nil {
				return pl.plan, stop(err)
			}
		}
		e.emit(Event{Kind: "start", Address: addr, Action: it.change.Action})
		if next := pl.batch(i); !batched && len(next) > 1 {
			specs := make([]any, len(next))
			for j, n := range next {
				specs[j] = n.spec
			}
			n, err := it.typ.CreateBatch(c, specs)
			batch, made = next[:n], err == nil
			if err != nil && ctx.Err() != nil {
				missing, kerr := e.keep(c, st, batch)
				if missing != nil {
					addr = missing.res.Address()
				}
				return pl.plan, errors.Join(failed(addr, err), kerr)
			}
		}
		if err := e.applyItem(c, st, pl, it, changed); err != nil {
			return pl.plan, stop(failed(addr, err))
		}
		if len(batch) > 0 {
			batch = batch[1:]
		}
		it.there = true
		e.emit(Event{Kind: "done", Address: addr, Action: it.change.Action})
	}
	dropLeft := func() {
		for _, rec := range pl.left {
			drop(st, rec)
		}
	}
	dropLeft()
	late := pl.steps[len(pl.items)]
	if len(late) == 0 {
		st.Forgotten = nil
	}
	// Every change is in the journal: the whole state is written once, and
	// the journal emptied. The items took over what `tend import` named.
	st.Imports = nil
	if err := e.Store.Save(st); err != nil {
		return pl.plan, err
	}
	if len(late) == 0 {
		return pl.plan, e.pruneProviders(st)
	}
	for _, rec := range late {
		if err := remove(rec); err != nil {
			return pl.plan, err
		}
	}
	dropLeft()
	st.Forgotten = nil
	if err := e.Store.Save(st); err != nil {
		return pl.plan, err
	}
	return pl.plan, e.pruneProviders(st)
}

// deleteRecord deletes a resource and removes its record, or leaves that to
// the end of the apply (resource.Ctx.Left). One to forget only moves to the
// state's forgotten records.
func (e *Engine) deleteRecord(c *resource.Ctx, st *state.State, pl *planned, rec *state.Record) error {
	if pl.actions[recKey(rec)] == Forget {
		drop(st, rec)
		return e.Store.Forget(st, rec)
	}
	t := e.Registry[rec.Type]
	wanted := pl.release(c, t, rec)
	unkeep := pl.keepForgotten(c)
	c.Left = false
	if why := pl.notIts(t, rec); why != "" {
		c.Logf("not deleting what is at %s: %s", e.shownRecord(c, t, rec), why)
	} else if err := t.Delete(c, rec); err != nil {
		return fmt.Errorf("delete %s: %w", e.shownRecord(c, t, rec), err)
	}
	unkeep()
	for _, p := range wanted {
		delete(c.Leaving, p)
	}
	if c.Left {
		pl.left = append(pl.left, rec)
		if st.Resources[rec.Address] != nil {
			return nil
		}
		// Replaced: back at its address until its replacement is
		// recorded there, so the next plan replaces it again if that
		// fails.
		drop(st, rec)
		st.Resources[rec.Address] = rec
		return e.Store.Commit(st, rec.Address)
	}
	drop(st, rec)
	// Its path is no longer one that a removal still to come deletes: what
	// an archive puts there next is the archive's.
	if t.ClaimsPath && c.Leaving[rec.ID] {
		for _, p := range pl.plan.names.of(rec.ID) {
			delete(c.Leaving, p)
			delete(c.Managed, p)
		}
	}
	return e.Store.Commit(st, rec.Address)
}

// drop takes rec out of the state.
func drop(st *state.State, rec *state.Record) {
	if st.Resources[rec.Address] == rec {
		delete(st.Resources, rec.Address)
	}
	st.Deposed = slices.DeleteFunc(st.Deposed, func(r *state.Record) bool { return r == rec })
}

// batch returns the items from pl.items[i] on that a resource.Batcher type may
// make in one go: resources of its type to create, none of them there. Nothing
// the apply does to the host comes between them: they end at a removal, at
// another type's resource and at any other change. None depends on another,
// also not through an unchanged one: what a resource depends on is done
// before it, such as a package that brings the repository of the next.
func (pl *planned) batch(i int) []*item {
	first := pl.items[i]
	if !first.typ.Batches() {
		return nil
	}
	var items []*item
	waits := map[string]bool{} // the graph.Names of items, and of what depends on them
	wait := func(it *item) {
		for _, n := range graph.Names(it.res.Address()) {
			waits[n] = true
		}
	}
	for j, it := range pl.items[i:] {
		if it.typ != first.typ || j > 0 && len(pl.steps[i+j]) > 0 {
			break
		}
		after := slices.ContainsFunc(deps(it.res), func(addr string) bool { return waits[addr] })
		if it.change == nil {
			if after {
				wait(it)
			}
			continue
		}
		if after {
			break
		}
		if it.exists || it.claim != nil || it.deleteFirst != nil || !(it.recreate || it.change.Action == Create || it.change.Action == Replace) {
			break
		}
		items = append(items, it)
		wait(it)
	}
	return items
}

// keep records the items of a batch that are on the host by now, when the
// apply ends before their turn: tend made them. It returns the first that is
// not, or nil.
func (e *Engine) keep(c *resource.Ctx, st *state.State, batch []*item) (missing *item, err error) {
	// The run may have been stopped.
	defer func(ctx context.Context) { c.Context = ctx }(c.Context)
	c.Context = context.WithoutCancel(c.Context)
	for _, it := range batch {
		if _, ok, rerr := it.typ.Read(c, it.spec); rerr != nil || !ok {
			err = errors.Join(err, rerr)
			if missing == nil {
				missing = it
			}
			continue
		}
		if rerr := e.record(c, st, it, it.ownership, nil, nil, serial(st, it)); rerr != nil {
			err = errors.Join(err, fmt.Errorf("%s: %w", it.res.Address(), rerr))
			continue
		}
		e.emit(Event{Kind: "log", Address: it.res.Address(), Message: "recorded: it is there, though the apply ended before it was done with it"})
	}
	return missing, err
}

// serial is the place in the order of removal of an item that is created:
// one created again keeps its own.
func serial(st *state.State, it *item) int {
	if it.recreate {
		return st.Resources[it.res.Address()].Serial
	}
	return st.Serial
}

// applyItem executes one desired resource's change and records the result.
func (e *Engine) applyItem(c *resource.Ctx, st *state.State, pl *planned, it *item, changed map[string]bool) error {
	addr := it.res.Address()
	t, ch := it.typ, it.change
	old := st.Resources[addr]

	if it.claim != nil {
		if err := t.Claim(c, it.claim, it.imp); err != nil {
			return err
		}
	}
	// A replaced record was deposed before anything ran (rehome): it is
	// kept until its delete runs, even across a crash.
	switch {
	case it.recreate, ch.Action == Replace, ch.Action == Create:
		return e.create(c, st, pl, it, changed)
	case ch.Action == Update:
		c.Applied, _ = t.Decode(old.Spec)
		err := t.Update(c, it.spec, old.Data, it.settled)
		c.Applied = nil
		if errors.Is(err, resource.ErrDisappeared) && !t.NeedsImport() && pl.disturbed(it, changed) {
			// Gone with what this run changed, as a package is with the
			// environment it was in, not deleted by someone else: it is made
			// again, as when the plan finds it missing. One that needs an
			// import may be there without tend's mark: the next plan looks
			// (match).
			it.recreate = true
			return e.create(c, st, pl, it, changed)
		}
		if err != nil {
			return err
		}
		if err := e.record(c, st, it, it.ownership, old.Data, old.Observed, old.Serial); err != nil {
			return err
		}
		changed[addr] = true
	case ch.Action == Move || ch.Action == Trigger || ch.Action == Import:
		if err := e.refreshRecord(st, it); err != nil {
			return err
		}
	}

	// Update, Move, Import and Trigger: fire the trigger action if a trigger
	// changed, the strongest of those that fired. Running it is a change that
	// fires triggers in turn.
	var fired []string
	for _, src := range ch.TriggeredBy {
		if changed[src] {
			fired = append(fired, it.fires[src])
		}
	}
	if len(fired) == 0 {
		return nil
	}
	changed[addr] = true
	c.Ignored = it.settled
	defer func() { c.Ignored = nil }()
	return t.Trigger(c, it.spec, t.StrongestAction(fired...))
}

// create makes the resource of an item exist, or adopts it, and records it.
func (e *Engine) create(c *resource.Ctx, st *state.State, pl *planned, it *item, changed map[string]bool) error {
	t, addr := it.typ, it.res.Address()
	if came, err := treeCame(c, it); err != nil {
		return err
	} else if came {
		c.Logf(leftForPlan, it.id)
		return e.record(c, st, it, it.ownership, nil, nil, serial(st, it))
	}
	data, existed, err := t.Create(c, it.spec)
	if err != nil {
		return err
	}
	// Ownership follows the plan: what existed when the plan was made
	// is adopted, and what an earlier resource in this run brought
	// into being, such as a unit a package installs, is owned. When a
	// record was deleted first, what was there after that is not
	// tend's, such as the directory an archive was extracted into.
	own := it.ownership
	if it.deleteFirst != nil && existed && !it.setting && !t.NeedsImport() && it.imp == nil {
		own = state.Adopted
	}
	if !existed {
		own = state.Owned
	}
	// Links changed in this run lead the new path to what the old record
	// has after all: it stays what it was. A link that took the place of
	// that leads to what is not the record's.
	if existed && it.change.Action == Replace && it.deleteFirst == nil && realID(t, it.spec, it.id) == pl.plan.names.records[it.rec] && !linkedOver(t, it.rec) {
		own, data = it.rec.Ownership, it.rec.Data
	}
	if err := e.record(c, st, it, own, data, nil, serial(st, it)); err != nil {
		return err
	}
	changed[addr] = true
	return nil
}

// leftForPlan says that a resource.TreeDeleter type left what is at a path.
const leftForPlan = "%s came during this apply, so it is left there: the next plan lists what is in it, and its apply deletes it"

// treeCame reports whether the tree that an item is to delete came since the
// plan was made, which found nothing there.
func treeCame(c *resource.Ctx, it *item) (bool, error) {
	if !it.absent || !it.typ.DeletesTree() || len(diff(it.live, it.desired, nil)) > 0 {
		return false, nil
	}
	live, _, err := it.typ.Read(c, it.spec)
	return err == nil && len(diff(live, it.desired, nil)) > 0, err
}

// recheck gives an item that is to be absent, and was when the plan was made,
// an update when a resource it depends on brought it back in this run, as a
// package does the default site that the config wants gone. The plan could not
// see it, and a next one would only undo what this apply did.
func (e *Engine) recheck(c *resource.Ctx, pl *planned, it *item, changed map[string]bool) (back bool, err error) {
	if !it.absent || it.change != nil && it.change.Action != Move || !pl.disturbed(it, changed) {
		return false, nil
	}
	live, _, err := it.typ.Read(c, it.spec)
	if err != nil {
		return false, fmt.Errorf("read: %w", err)
	}
	ignored := func(attr string) bool { _, ok := it.settled[attr]; return ok }
	if len(diff(live, it.desired, ignored)) == 0 {
		return false, nil
	}
	if it.typ.DeletesTree() {
		c.Logf(leftForPlan, it.id)
		return false, nil
	}
	it.change = &Change{Address: it.res.Address(), Type: it.res.Type, ID: it.id, Action: Update, Setting: it.setting, Absent: true}
	return true, nil
}

// disturbed reports whether a resource that the item depends on, or did at the
// last apply, directly or not, was changed or removed in this run.
func (pl *planned) disturbed(it *item, changed map[string]bool) bool {
	since := func(it *item) graph.Resource {
		r := it.res
		r.DependsOn = slices.Concat(r.DependsOn, it.depended)
		return r
	}
	byName := map[string][]graph.Resource{}
	for _, other := range pl.items {
		for _, n := range graph.Names(other.res.Address()) {
			byName[n] = append(byName[n], since(other))
		}
	}
	for addr, is := range changed {
		if is && dependsOn(byName, since(it), addr) {
			return true
		}
	}
	return false
}

// record observes a resource after it was applied and saves its record,
// with serial as its place in the order of removal: the state's serial for
// a resource tend just created or adopted. After an update (prev is the
// previous observation), attributes whose manual changes are ignored keep
// their previous value, or its absence, unless the config changed them, so
// they stay ignored.
//
// One that was created but cannot be observed is recorded all the same, as
// it was meant to be, and the error returned: without the record, the next
// plan would take tend's own work for what was there before, and the data
// its removal needs would be lost.
func (e *Engine) record(c *resource.Ctx, st *state.State, it *item, own state.Ownership, data []byte, prev map[string]any, serial int) error {
	// The change is made: it is recorded even when the run was stopped since,
	// or the next plan would take the resource for one that was there before.
	defer func(ctx context.Context) { c.Context = ctx }(c.Context)
	c.Context = context.WithoutCancel(c.Context)
	live, ok, err := it.typ.Read(c, it.spec)
	if err != nil {
		err = fmt.Errorf("read after apply: %w", err)
	} else if !ok {
		err = fmt.Errorf("%s does not exist after apply", it.id)
	}
	if err != nil {
		if prev != nil {
			return err
		}
		live = it.desired
	}
	if prev != nil {
		keepIgnored(it.res.Lifecycle, live, prev, it.desired)
	}
	st.Resources[it.res.Address()] = &state.Record{
		Address:        it.res.Address(),
		Type:           it.res.Type,
		ID:             it.id,
		Ownership:      own,
		Provider:       it.typ.Provider,
		Spec:           it.stored,
		Sensitive:      it.res.Sensitive,
		Secrets:        secretsOf(it.res, it.stored),
		Observed:       live,
		Data:           data,
		DependsOn:      deps(it.res),
		TriggeredBy:    it.res.TriggeredBy,
		TriggerActions: it.res.TriggerActions,
		Lifecycle:      it.res.Lifecycle,
		Serial:         serial,
	}
	return errors.Join(err, e.Store.Commit(st, it.res.Address()))
}

// refreshRecord takes a resource's new spec, dependencies and lifecycle
// into its record. A record this changes is committed, as a changed
// resource's is: it holds even when a later resource fails.
func (e *Engine) refreshRecord(st *state.State, it *item) error {
	rec, changed, err := refreshed(it)
	if err != nil || !changed {
		return err
	}
	*it.rec = rec
	return e.Store.Commit(st, rec.Address)
}

// refreshed is the record an item goes on with, as an apply that changes
// nothing on the host leaves it, and whether that differs from the record as
// it is: the new spec, dependencies and lifecycle, and the live state as
// observed by the plan. The host matches the config, so a manual change that
// made it match is accepted. Attributes whose manual changes are ignored
// keep their recorded value, or its absence, unless the config changed them,
// so they stay ignored.
func refreshed(it *item) (state.Record, bool, error) {
	rec := *it.rec
	rec.Ownership = it.ownership
	rec.Provider, rec.Spec, rec.DependsOn, rec.Lifecycle = it.typ.Provider, it.stored, deps(it.res), it.res.Lifecycle
	rec.TriggeredBy, rec.TriggerActions = it.res.TriggeredBy, it.res.TriggerActions
	rec.Sensitive, rec.Secrets = it.res.Sensitive, secretsOf(it.res, it.stored)
	rec.Observed = map[string]any{}
	maps.Copy(rec.Observed, it.live)
	keepIgnored(it.res.Lifecycle, rec.Observed, it.rec.Observed, it.desired)
	before, err := json.Marshal(it.rec)
	if err != nil {
		return rec, false, fmt.Errorf("encode state: %w", err)
	}
	after, err := json.Marshal(rec)
	if err != nil {
		return rec, false, fmt.Errorf("encode state: %w", err)
	}
	return rec, !bytes.Equal(before, after), nil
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

// takeLifecycles puts what the config says about each record's lifecycle in
// the record before anything runs, and returns the addresses it changed: what
// a person set there, such as on_remove = "forget", decides about the
// resource even when the apply fails before it gets to it. A record that is
// replaced takes the on_remove alone, since prevent_destroy is for what
// replaces it, and the plan that deletes it was approved; one that leaves the
// config takes the on_remove of a removed block.
func takeLifecycles(st *state.State, g *graph.Graph, items []*item) []string {
	config := map[string]graph.Lifecycle{}
	for _, it := range items {
		config[it.res.Address()] = it.res.Lifecycle
	}
	rules := g.RemovalRules()
	var touched []string
	for _, rec := range allRecords(st) {
		lc, ok := config[rec.Address]
		switch {
		case !ok:
			lc = rec.Lifecycle
			lc.OnRemove = rules.OnRemove(rec.Address, lc.OnRemove)
		case st.Resources[rec.Address] != rec:
			on := lc.OnRemove
			lc = rec.Lifecycle
			lc.OnRemove = on
		}
		if !reflect.DeepEqual(rec.Lifecycle, lc) {
			rec.Lifecycle = lc
			touched = append(touched, rec.Address)
		}
	}
	return touched
}

// deps lists everything a resource must be deleted before.
func deps(r graph.Resource) []string {
	return slices.Concat(r.DependsOn, r.TriggeredBy)
}
