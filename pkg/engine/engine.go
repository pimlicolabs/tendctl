package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/pimlicolabs/tendctl/pkg/graph"
	"github.com/pimlicolabs/tendctl/pkg/hostenv"
	"github.com/pimlicolabs/tendctl/pkg/provider"
	"github.com/pimlicolabs/tendctl/pkg/resource"
	"github.com/pimlicolabs/tendctl/pkg/secret"
	"github.com/pimlicolabs/tendctl/pkg/state"
)

// ErrPlanChanged means the approved plan was for a different state or the
// host changed between the plan and the apply.
var ErrPlanChanged = errors.New("the host changed since the plan was made; run plan again")

// ErrUndecided means the plan has problems only the config can settle, such
// as what happens to an adopted resource it no longer has, a removal that
// cannot go ahead, or a type that does not work on this system.
var ErrUndecided = errors.New("the plan has problems")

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
	// Providers are the binaries of the providers that the graph declares
	// (graph.Graph.Providers).
	Providers []provider.Binary
	// OnEvent receives progress; it may be nil.
	OnEvent func(Event)
	// Reveal is set for a person who asked to see what is hidden, on a
	// terminal: Plan gives Plan.Clear as well, and errors and events hide
	// nothing. The plan itself, which an apply compares, and the state are the
	// same as without it.
	Reveal bool

	// elsewhere are the types that do not work on this system. A run has them
	// here, not in Registry, so nothing is asked of them.
	elsewhere resource.Registry
	// texts are the sensitive ones of a run, which nothing it says has, and
	// given are the resources of its config by address (setTexts).
	texts *secret.Texts
	given map[string]graph.Resource
}

func (e *Engine) emit(ev Event) {
	if e.OnEvent != nil {
		ev.Message = e.saidText(ev.Message)
		e.OnEvent(ev)
	}
}

func (e *Engine) newCtx(ctx context.Context, current *string) *resource.Ctx {
	return &resource.Ctx{
		Context:    resource.WithInterrupt(ctx),
		DataDir:    e.Store.DataDir(),
		ShowOutput: e.Reveal,
		Ephemeral: func() (map[string]string, error) {
			resolve := e.given[*current].Ephemeral
			if resolve == nil {
				return nil, errors.New("missing ephemeral inputs for command")
			}
			values, err := resolve()
			if err != nil {
				return nil, err
			}
			for _, text := range values {
				e.texts.Add(text)
			}
			return values, nil
		},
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
	e, end, err := e.withProviders(g, st)
	if err != nil {
		return nil, err
	}
	defer end()
	e.setTexts(g, st)
	defer func() { err = e.said(err) }()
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
	if approved != nil {
		if err := approved.CheckState(e.Store.Name()); err != nil {
			return nil, err
		}
	}
	unlock, err := e.Store.Lock()
	if err != nil {
		return nil, err
	}
	defer unlock()
	st, err := e.Store.Load()
	if err != nil {
		return nil, err
	}
	e, end, err := e.withProviders(g, st)
	if err != nil {
		return nil, err
	}
	defer end()
	e.setTexts(g, st)
	defer func() { err = e.said(err) }()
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

	// changed holds the resources that this run changed, or adopted: what
	// depends on them may not be as the plan found it (disturbed).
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
	// remove deletes or forgets a record.
	remove := func(rec *state.Record) error {
		current = rec.Address
		hostenv.Refresh()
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
	touched := append(rehome(st, pl), takeLifecycles(st, g, pl.items)...)
	owed := rehomeDue(st, pl)
	if keepListed(st, pl) {
		err = e.Store.Save(st)
	} else if owed || len(touched) > 0 {
		err = e.Store.Commit(st, touched...)
	}
	if err != nil {
		return pl.plan, err
	}
	// batch holds the items that were made in one go with the one Apply is
	// at, and have no record yet: that one, then those whose turn is still to
	// come. made says that all of them were.
	var batch []*item
	made := false
	// stop is err, once what is there of the batch is recorded.
	stop := func(err error) error {
		if _, kerr := e.keep(c, st, pl, batch); kerr != nil {
			return errors.Join(err, kerr)
		}
		return err
	}
	for i, it := range pl.items {
		pl.turn = i
		for _, rec := range pl.steps[i] {
			if err := remove(rec); err != nil {
				return pl.plan, err
			}
		}
		addr := it.res.Address()
		current = addr
		hostenv.Refresh()
		if err := e.recheck(c, pl, it, changed); err != nil {
			return pl.plan, stop(failed(addr, err))
		}
		if it.change == nil && st.Due[it.key()] != nil && !it.waits {
			it.change = it.trigger() // by what no plan could see, as recheck finds
		}
		if it.change == nil {
			if err := e.refreshRecord(st, pl, it); err != nil {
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
			for _, it := range batch {
				it.batched = true
			}
			if err != nil && ctx.Err() != nil {
				missing, kerr := e.keep(c, st, pl, batch)
				if missing != nil {
					addr = missing.res.Address()
				}
				return pl.plan, errors.Join(failed(addr, err), kerr)
			}
		}
		if err := e.applyItem(c, st, pl, it, changed); err != nil {
			return pl.plan, stop(errors.Join(failed(addr, err), e.oweForPart(c, st, pl, it)))
		}
		if len(batch) > 0 {
			batch = batch[1:]
		}
		it.there = true
		e.emit(Event{Kind: "done", Address: addr, Action: it.change.Action})
	}
	dropLeft := func() {
		for _, rec := range pl.kept {
			drop(st, rec)
		}
	}
	dropLeft()
	// The items took over what `tend import` named.
	st.Imports = nil
	pl.turn = len(pl.items)
	removeLast := func(recs []*state.Record) error {
		for _, rec := range recs {
			if err := remove(rec); err != nil {
				return err
			}
		}
		dropLeft()
		return nil
	}
	if len(slices.Concat(pl.steps[pl.turn:]...)) > 0 {
		// Every change is in the journal: the whole state is written here, and
		// the journal emptied.
		settleLeft(st)
		if err := e.Store.Save(st); err != nil {
			return pl.plan, err
		}
	}
	if err := removeLast(pl.steps[pl.turn]); err != nil {
		return pl.plan, err
	}
	late, err := lateOrder(g, pl.items, func(it *item) bool { return st.Due[it.key()] != nil })
	if err != nil {
		return pl.plan, err
	}
	for i, it := range late {
		if st.Due[it.key()] == nil {
			continue
		}
		addr := it.res.Address()
		current = addr
		hostenv.Refresh()
		if err := before(addr); err != nil {
			return pl.plan, err
		}
		if it.change = it.late; it.change == nil {
			it.change = it.trigger()
		}
		it.waits, pl.toRun = false, late[i+1:]
		e.emit(Event{Kind: "start", Address: addr, Action: Trigger})
		if err := e.pay(c, st, pl, it, changed); err != nil {
			return pl.plan, failed(addr, err)
		}
		e.emit(Event{Kind: "done", Address: addr, Action: Trigger})
	}
	if err := removeLast(pl.steps[pl.turn+1]); err != nil {
		return pl.plan, err
	}
	// Nothing is left to do for what they listed until now (item.sources).
	for _, it := range pl.items {
		rec := st.Resources[it.res.Address()]
		rec.TriggeredBy, rec.TriggerActions = it.res.TriggeredBy, it.res.TriggerActions
	}
	st.Forgotten, st.Listed = nil, nil
	st.Providers = nil
	for _, p := range g.Providers {
		if st.Providers == nil {
			st.Providers = map[string]string{}
		}
		st.Providers[p.Name] = p.Source
	}
	settleLeft(st)
	if err := e.Store.Save(st); err != nil {
		return pl.plan, err
	}
	return pl.plan, e.pruneProviders(st)
}

// deleteRecord deletes a resource and removes its record, or leaves that to
// the end of the apply (resource.Ctx.Left) or to the item that makes its file
// its own (awaited). One to forget only moves to the state's forgotten records.
// What it triggers is owed its action.
func (e *Engine) deleteRecord(c *resource.Ctx, st *state.State, pl *planned, rec *state.Record) error {
	if pl.actions[recKey(rec)] == Forget {
		drop(st, rec)
		return e.Store.Forget(st, rec)
	}
	t := e.Registry[rec.Type]
	wanted := pl.release(c, t, rec)
	unkeep := pl.keepForgotten(c)
	c.Left = false
	made := pl.madeAt(rec, pl.turn)
	reacts := func(it *item) bool { return it.at >= pl.turn || it.at < made }
	listed := len(pl.triggers(st, rec.Address, reacts)) > 0
	var was sight
	if listed {
		was = see(c, t, rec.Spec)
	}
	// What it deleted, if anything: it can have been gone, or stay for another
	// resource.
	deleted := func() {
		if listed && !was.same(see(c, t, rec.Spec)) {
			owe(st, pl, rec.Address, reacts)
			if it := pl.clears[rec]; it != nil && it.prior == rec {
				// Until that is made nothing is at the path, also when this apply
				// ends before: the action is due for both.
				names := graph.Names(rec.Address)
				owe(st, pl, it.res.Address(), func(it *item) bool { return reacts(it) && it.lists(names) })
			}
		}
	}
	if why := pl.notIts(t, rec); why != "" {
		c.Logf("not deleting what is at %s: %s", e.shownRecord(c, t, rec), why)
	} else if err := t.Delete(c, rec); err != nil {
		deleted()
		return errors.Join(fmt.Errorf("delete %s: %w", e.shownRecord(c, t, rec), err), e.Store.Commit(st))
	} else {
		deleted()
	}
	unkeep()
	for _, p := range wanted {
		delete(c.Leaving, p)
	}
	if pl.awaited(rec, pl.turn) {
		pl.kept = append(pl.kept, rec)
		return e.Store.Commit(st)
	}
	if c.Left {
		pl.kept = append(pl.kept, rec)
		if st.Resources[rec.Address] != nil {
			return e.Store.Commit(st)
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

// awaited reports whether an item whose turn comes at step or later makes its
// own a file that tend made through rec and that is still there. Until that
// turn only rec says that tend made it, which the next apply must know if this
// one ends before.
func (pl *planned) awaited(rec *state.Record, step int) bool {
	return slices.ContainsFunc(pl.items[step:], func(it *item) bool {
		return slices.ContainsFunc(it.takes[rec], func(file string) bool {
			_, err := os.Lstat(file)
			return err == nil
		})
	})
}

// dropTaken drops the deleted records that stayed for the item alone, now that
// its own says whose their files are, and returns their addresses.
func (pl *planned) dropTaken(st *state.State, it *item) []string {
	var addrs []string
	for _, rec := range pl.kept {
		if it.takes[rec] != nil && !pl.awaited(rec, it.at+1) {
			drop(st, rec)
			addrs = append(addrs, rec.Address)
		}
	}
	return addrs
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
func (e *Engine) keep(c *resource.Ctx, st *state.State, pl *planned, batch []*item) (missing *item, err error) {
	// The run may have been stopped.
	defer func(ctx context.Context) { c.Context = ctx }(c.Context)
	c.Context = context.WithoutCancel(c.Context)
	for _, it := range batch {
		if _, ok, rerr := it.typ.Read(c, it.spec); rerr != nil || !ok {
			if rerr != nil { // it can be there
				oweFor(st, pl, it)
				err = errors.Join(err, rerr, e.Store.Commit(st))
			}
			if missing == nil {
				missing = it
			}
			continue
		}
		oweFor(st, pl, it)
		if rerr := e.record(c, st, pl, it, it.ownership, nil, nil, serial(st, it)); rerr != nil {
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

// owe notes that a change of the resource at src, which reached the host, asks
// for the trigger action of what it triggers: each item for which reacts holds, and
// each record that leaves and is still there, as the next config can go back to
// it. The commit of the change writes the notes, so that no apply that ends before
// the action loses it.
func owe(st *state.State, pl *planned, src string, reacts func(*item) bool) {
	left := pl.left(src)
	since := time.Now().UTC().Truncate(time.Second)
	for _, it := range pl.triggers(st, src, reacts) {
		addr := it.res.Address()
		if it.leaves {
			addr = it.rec.Address
		}
		st.Owe(it.key(), addr, src, state.Owed{Action: it.firedBy(src, left, it.due), Since: since})
	}
}

// oweFor is owe for a change of the item itself.
func oweFor(st *state.State, pl *planned, it *item) {
	owe(st, pl, it.res.Address(), it.isOther)
}

func (it *item) isOther(other *item) bool { return other != it }

// triggers returns what a change of the resource at src triggers (owe).
func (pl *planned) triggers(st *state.State, src string, reacts func(*item) bool) []*item {
	names := graph.Names(src)
	var out []*item
	for _, it := range pl.toRun {
		if reacts(it) && it.lists(names) {
			out = append(out, it)
		}
	}
	for _, it := range pl.leaving {
		if it.lists(names) && (st.Resources[it.rec.Address] == it.rec || slices.Contains(st.Deposed, it.rec)) {
			out = append(out, it)
		}
	}
	return out
}

// sight is what a resource looked like on the host. It is not known when it
// could not be read.
type sight struct {
	live          map[string]any
	exists, known bool
}

// see reads what a record describes, also when the run was stopped.
func see(c *resource.Ctx, t *resource.Type, spec json.RawMessage) sight {
	s, err := t.Decode(spec)
	if err != nil {
		return sight{}
	}
	return seeSpec(c, t, s)
}

func seeSpec(c *resource.Ctx, t *resource.Type, spec any) sight {
	defer func(ctx context.Context) { c.Context = ctx }(c.Context)
	c.Context = context.WithoutCancel(c.Context)
	live, exists, err := t.Read(c, spec)
	return sight{live, exists, err == nil && (exists || !c.Unseen)}
}

// same reports whether nothing changed between two sights, for sure.
func (s sight) same(now sight) bool {
	return s.known && now.known && s.exists == now.exists && len(diff(s.live, now.live, nil)) == 0
}

// oweForPart is owe for an item whose change failed, when the host is not as it
// was, or cannot be read: a next plan can find that nothing is left to do for it.
func (e *Engine) oweForPart(c *resource.Ctx, st *state.State, pl *planned, it *item) error {
	addr := it.res.Address()
	if len(pl.triggers(st, addr, it.isOther)) == 0 {
		return nil
	}
	defer it.surveying(c)()
	if (sight{it.live, it.exists, true}).same(seeSpec(c, it.typ, it.spec)) {
		return nil
	}
	oweFor(st, pl, it)
	return e.Store.Commit(st)
}

// pay runs the trigger action that is due for an item, if any and unless that
// waits for the end: of several, the strongest. Only when that worked is it no
// longer due. Running it is a change that fires triggers in turn.
func (e *Engine) pay(c *resource.Ctx, st *state.State, pl *planned, it *item, changed map[string]bool) error {
	addr := it.res.Address()
	due := st.Due[it.key()]
	if due == nil || it.waits {
		return nil
	}
	by := slices.Sorted(maps.Keys(due.By))
	var actions []string
	for _, src := range by {
		actions = append(actions, it.firedBy(src, pl.left(src), due))
	}
	action := it.typ.StrongestAction(actions...)
	if len(it.change.TriggeredBy) == 0 { // the plan could not say it
		msg := "triggered by " + strings.Join(by, ", ")
		if action != "" {
			msg = action + ", " + msg
		}
		c.Logf("%s", msg)
	}
	changed[addr] = true
	c.Ignored = it.settled
	defer func() { c.Ignored = nil }()
	if err := it.typ.Trigger(c, it.spec, action); err != nil {
		return err
	}
	st.Settle(it.key())
	oweFor(st, pl, it)
	return e.Store.Commit(st)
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
	case ch.Recorded:
		// A new check is asked again, as for one that is new: what this run did
		// before can have changed the answer. One that stayed the same is not, as
		// when nothing was changed.
		if was, err := t.Decode(old.Spec); err != nil || t.ID(was) != t.ID(it.spec) {
			_, ok, err := t.Read(c, it.spec)
			if err != nil {
				return fmt.Errorf("read: %w", err)
			}
			if !ok {
				c.Logf("%s now, so the command runs", c.Unmet.Now)
				it.recreate = true
				return e.create(c, st, pl, it, changed)
			}
		}
		if err := e.refreshRecord(st, pl, it); err != nil {
			return err
		}
	case ch.Action == Update:
		c.Applied, _ = t.Decode(old.Spec)
		c.Recorded = old.Observed
		err := t.Update(c, it.spec, old.Data, it.settled)
		c.Applied, c.Recorded = nil, nil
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
		changed[addr] = true
		oweFor(st, pl, it)
		if c.Started {
			st.Settle(it.key())
		}
		if err := e.record(c, st, pl, it, it.ownership, old.Data, old.Observed, old.Serial); err != nil {
			return err
		}
	case ch.Action == Move || ch.Action == Trigger || ch.Action == Import:
		if err := e.refreshRecord(st, pl, it); err != nil {
			return err
		}
	}
	return e.pay(c, st, pl, it, changed)
}

// create makes the resource of an item exist, or adopts it, and records it. One
// that tend did not start itself runs the trigger action that is due.
func (e *Engine) create(c *resource.Ctx, st *state.State, pl *planned, it *item, changed map[string]bool) error {
	t, addr := it.typ, it.res.Address()
	if came, err := treeCame(c, it); err != nil {
		return err
	} else if came {
		c.Logf(leftForPlan, it.id)
		return e.record(c, st, pl, it, it.ownership, nil, nil, serial(st, it))
	}
	data, before, err := t.Create(c, it.spec)
	if err != nil {
		return err
	}
	existed := before != nil
	// Ownership follows the plan: what existed when the plan was made
	// is adopted. When a record was deleted first, what was there after
	// that is not tend's, such as the directory an archive was extracted
	// into.
	own := it.ownership
	if existed && !it.exists && !it.batched {
		own = it.found
	}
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
	if own == state.Adopted && !it.change.Adopt && it.rec == nil {
		c.Logf("%s was there already, which the plan could not see: adopted", it.id)
	}
	changed[addr] = true
	// What it found decides, and not what the plan saw. A batch made what is
	// there, and a replaced resource that is still there goes later.
	if it.batched || !existed || it.oldGoes && it.deleteFirst == nil || len(diff(before, it.desired, nil)) > 0 {
		oweFor(st, pl, it)
	}
	if c.Started {
		st.Settle(it.key())
	}
	if err := e.record(c, st, pl, it, own, data, nil, serial(st, it)); err != nil {
		return err
	}
	return e.pay(c, st, pl, it, changed)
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
func (e *Engine) recheck(c *resource.Ctx, pl *planned, it *item, changed map[string]bool) error {
	if !it.absent || it.change != nil && it.change.Action != Move || !pl.disturbed(it, changed) {
		return nil
	}
	live, _, err := it.typ.Read(c, it.spec)
	if err != nil {
		return fmt.Errorf("read: %w", err)
	}
	ignored := func(attr string) bool { _, ok := it.settled[attr]; return ok }
	if len(diff(live, it.desired, ignored)) == 0 {
		return nil
	}
	if it.typ.DeletesTree() {
		c.Logf(leftForPlan, it.id)
		return nil
	}
	it.change = &Change{Address: it.res.Address(), Type: it.res.Type, ID: it.id, Action: Update, Setting: it.setting, Absent: true}
	return nil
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
func (e *Engine) record(c *resource.Ctx, st *state.State, pl *planned, it *item, own state.Ownership, data []byte, prev map[string]any, serial int) error {
	// The change is made: it is recorded even when the run was stopped since,
	// or the next plan would take the resource for one that was there before.
	defer func(ctx context.Context) { c.Context = ctx }(c.Context)
	c.Context = context.WithoutCancel(c.Context)
	live, ok, err := it.read(c)
	if err != nil {
		err = fmt.Errorf("read after apply: %w", err)
	} else if !ok {
		err = e.absentAfter(c, it)
	}
	if err != nil {
		if prev != nil {
			return errors.Join(err, e.Store.Commit(st)) // what the change owes
		}
		live = it.desired
	}
	if prev != nil {
		keepIgnored(it.settled, live, prev)
	}
	triggeredBy, triggerActions := it.sources()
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
		TriggeredBy:    triggeredBy,
		TriggerActions: triggerActions,
		Lifecycle:      it.res.Lifecycle,
		Serial:         serial,
	}
	return errors.Join(err, e.Store.Commit(st, append(pl.dropTaken(st, it), it.res.Address())...))
}

// absentAfter is the error of a resource that Read, right before this, reported
// absent although it was applied.
func (e *Engine) absentAfter(c *resource.Ctx, it *item) error {
	text := c.Unmet.Still
	switch {
	case c.Unseen:
		text = unread(c.Unmet)
	case !c.Started:
		text = c.Unmet.Now // it was there, so nothing made it
	}
	if text == "" {
		return fmt.Errorf("%s does not exist after apply", it.id)
	}
	switch printed := e.printed(c, it, c.Unmet.Printed, e.Reveal); printed {
	case "":
	case resource.OutputHidden:
		text += " " + printed
	default:
		text += ":\n" + printed
	}
	return errors.New(text)
}

// refreshRecord takes a resource's new spec, dependencies and lifecycle
// into its record. A record this changes is committed, as a changed
// resource's is: it holds even when a later resource fails.
func (e *Engine) refreshRecord(st *state.State, pl *planned, it *item) error {
	rec, changed, err := refreshed(it)
	if err != nil || !changed {
		return err
	}
	rec.TriggeredBy, rec.TriggerActions = it.sources()
	*it.rec = rec
	return e.Store.Commit(st, append(pl.dropTaken(st, it), rec.Address)...)
}

// sources returns what triggers the item, and the actions, as its record has them
// until the apply is done: also what the config no longer lists. That can change
// after the item's turn, and in the next apply when this one fails before.
func (it *item) sources() (by []string, actions map[string]string) {
	return alsoListed(it.res.TriggeredBy, it.res.TriggerActions, it.listed, it.listedActions)
}

// alsoListed returns what triggers a resource, and the actions, with what triggered
// it before and is not among it.
func alsoListed(now []string, nowActions map[string]string, before []string, beforeActions map[string]string) (by []string, actions map[string]string) {
	by, actions = slices.Clip(now), maps.Clone(nowActions)
	for _, src := range before {
		if slices.Contains(by, src) {
			continue
		}
		by = append(by, src)
		if a, ok := beforeActions[src]; ok {
			if actions == nil {
				actions = map[string]string{}
			}
			actions[src] = a
		}
	}
	return by, actions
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
	keepIgnored(it.settled, rec.Observed, it.rec.Observed)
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
// to that item's address. What a record lists as a trigger counts at its new
// address then too.
func rehome(st *state.State, pl *planned) []string {
	var touched []string
	items := pl.items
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
	for _, it := range slices.Concat(items, pl.leaving) {
		if rec := it.rec; rec != nil && !(slices.Equal(rec.TriggeredBy, it.listed) && maps.Equal(rec.TriggerActions, it.listedActions)) {
			rec.TriggeredBy, rec.TriggerActions = it.listed, it.listedActions
			touched = append(touched, rec.Address)
		}
	}
	return touched
}

// keepListed notes in the state what listed the items that have no record yet, and
// reports whether that changed anything. It stays there until an apply is done.
func keepListed(st *state.State, pl *planned) bool {
	listed := maps.Clone(st.Listed)
	for _, it := range pl.items {
		addr := it.res.Address()
		delete(listed, addr)
		if it.continues() || len(it.listed) == 0 {
			continue
		}
		if listed == nil {
			listed = map[string]state.Triggers{}
		}
		listed[addr] = state.Triggers{By: it.listed, Actions: it.listedActions}
	}
	if maps.EqualFunc(listed, st.Listed, func(a, b state.Triggers) bool { return slices.Equal(a.By, b.By) && maps.Equal(a.Actions, b.Actions) }) {
		return false
	}
	st.Listed = listed
	return true
}

// rehomeDue gives what is owed in the state to the items that setDue found for
// it, and reports whether that changed anything. What is owed to none stays
// until the apply has removed its record (settleLeft).
func rehomeDue(st *state.State, pl *planned) bool {
	due := map[string]*state.Due{}
	for _, to := range pl.dueToNone {
		due[to] = st.Due[to]
	}
	for _, it := range pl.items {
		if it.due != nil {
			due[it.key()] = it.due
		}
	}
	if maps.EqualFunc(due, st.Due, func(a, b *state.Due) bool { return reflect.DeepEqual(a, b) }) {
		return false
	}
	for _, to := range slices.Collect(maps.Keys(st.Due)) {
		if !slices.Contains(pl.dueToNone, to) {
			st.Settle(to)
		}
	}
	for _, it := range pl.items {
		if it.due == nil {
			continue
		}
		for src, owed := range it.due.By {
			st.Owe(it.key(), it.due.Address, src, owed)
		}
	}
	return true
}

// settleLeft drops what is owed to resources that no record has any more, once
// every item has one.
func settleLeft(st *state.State) {
	recorded := map[string]bool{}
	for _, rec := range allRecords(st) {
		recorded[rec.Type+" "+rec.ID] = true
	}
	for _, to := range slices.Sorted(maps.Keys(st.Due)) {
		if !recorded[to] {
			st.Settle(to)
		}
	}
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
