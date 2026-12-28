// Package engine plans and applies a graph on the host it runs on.
package engine

import (
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/pimlicolabs/tendctl/pkg/graph"
	"github.com/pimlicolabs/tendctl/pkg/resource"
	"github.com/pimlicolabs/tendctl/pkg/state"
)

// Action is what a plan does to one resource.
type Action string

const (
	Create  Action = "create"  // make it exist (or adopt it, when Adopt is set)
	Update  Action = "update"  // converge it to its spec
	Replace Action = "replace" // its identity changed: create the new one, delete the old (old first for resource.DeleteBeforeReplace types, for a path that is forgotten or under a resource.Refiller's, and when a record leaving the config must wait for the old one)
	Delete  Action = "delete"  // removed from the config: delete it
	Forget  Action = "forget"  // removed from the config with on_remove = "forget"
	Trigger Action = "trigger" // only its trigger action runs, because a trigger changed
	Move    Action = "move"    // renamed in the config, or given an identity another resource leaves: the record moves, the host is untouched
	Import  Action = "import"  // what is there becomes tend's own, as it is
	// Undecided: removed from the config, but tend adopted it, and nothing
	// says whether to delete or forget it. The plan has a problem for it.
	Undecided Action = "undecided"
)

// FieldDiff is one attribute that differs. Old is nil when absent.
type FieldDiff struct {
	Attr string `json:"attr"`
	Old  any    `json:"old"`
	New  any    `json:"new"`
}

// Change is one planned action.
type Change struct {
	Address string `json:"address"`
	Type    string `json:"type"`
	// ID is the identity on the host, or Address when there is none
	// (resource.KnownByAddress).
	ID     string `json:"id"`
	Action Action `json:"action"`
	// Adopt is set on a create or replace when the resource already exists
	// on the host, and on an update of what was a setting until now.
	Adopt bool `json:"adopt,omitempty"`
	// Import is set when an import makes what exists on the host tend's own.
	Import bool `json:"import,omitempty"`
	// Setting is set for a value the host always has: there is nothing to
	// adopt, and removing it leaves the value. A removal that deletes what tend
	// made for one (resource.Deleter) does not have it.
	Setting bool `json:"setting,omitempty"`
	// Absent is set when the resource keeps what is at its paths off the host:
	// Diff then has what is there now, to be deleted, and is empty when nothing
	// is.
	Absent bool `json:"absent,omitempty"`
	// Recorded is set on an update that only tend's records need: the host is as
	// the changed attributes want it.
	Recorded bool `json:"recorded,omitempty"`
	// Ownership is, for a resource that leaves the config, how it came
	// under tend's management.
	Ownership state.Ownership `json:"ownership,omitempty"`
	// OldID is the identity being replaced, and OldAction what happens to
	// it: Delete, Forget or Undecided. OldSetting is Setting of that.
	OldID      string `json:"old_id,omitempty"`
	OldAction  Action `json:"old_action,omitempty"`
	OldSetting bool   `json:"old_setting,omitempty"`
	// Takes lists what deleting the resource, or the one a replace deletes,
	// takes along, such as packages installed only for it, or what is in a
	// directory that is to be absent.
	Takes []string `json:"takes,omitempty"`
	// MovedFrom is the resource's previous address, when it was renamed in
	// the config.
	MovedFrom string      `json:"moved_from,omitempty"`
	Diff      []FieldDiff `json:"diff,omitempty"`
	// TriggeredBy lists what fires this resource's trigger action: the
	// resources that change, and those in Due. It is empty for a resource that
	// is not on the host yet: one that tend starts itself needs no action, and
	// whether something else has started it by then, as a package does its
	// service, shows only in the apply. What fires it after the turn of the
	// resource is in a second change of the resource, a trigger once all are done.
	TriggeredBy []string `json:"triggered_by,omitempty"`
	// Due holds those of TriggeredBy that changed in an earlier apply, after
	// which the action has not run, and when they did.
	Due map[string]time.Time `json:"due,omitempty"`
	// TriggerAction is the action that they fire together, for a type with
	// several: the strongest of theirs.
	TriggerAction string `json:"trigger_action,omitempty"`
	// TextDiff is a unified diff of the content a create, update or
	// replace writes, such as a file's text.
	TextDiff string `json:"text_diff,omitempty"`
	// Edits is set when TextDiff changes a part of a file that is there, and is
	// not the whole of a new one.
	Edits bool `json:"edits,omitempty"`
	// Sensitive is set when the content changes but must not be shown.
	Sensitive bool `json:"sensitive,omitempty"`
	// Hidden is a digest of the IDs, the content and what is taken along,
	// when a sensitive value was taken out of them.
	Hidden string `json:"hidden,omitempty"`
}

// Drift is a managed resource that was changed outside tend since the last
// apply.
type Drift struct {
	Address string `json:"address"`
	ID      string `json:"id"`
	// Gone is set when the resource no longer exists.
	Gone bool `json:"gone,omitempty"`
	// Reason says how that is when nothing was deleted, such as "its unless
	// fails" of an exec, and Printed is the end of what its check printed. That
	// can be another text each time, so two plans that differ in it alone are the
	// same. Without Gone, Reason says why the resource could not be read: it may
	// be there.
	Reason  string      `json:"reason,omitempty"`
	Printed string      `json:"printed,omitempty"`
	Diff    []FieldDiff `json:"diff,omitempty"`
}

// Problem is what the config must settle before the plan can be applied: a
// decision it needs, a removal that cannot go ahead, or a type that does not
// work on this system.
type Problem struct {
	Address string `json:"address"`
	Message string `json:"message"`
}

// Note is what a resource tells about the host that no apply changes, such as
// packages that nothing in the config declares.
type Note struct {
	Address string `json:"address"`
	Message string `json:"message"`
}

// Plan is what an apply would do. With Problems, an apply fails and changes
// nothing.
type Plan struct {
	Drift    []Drift   `json:"drift"`
	Changes  []Change  `json:"changes"`
	Problems []Problem `json:"problems,omitempty"`
	// Notes are for the reader: an approval does not cover them.
	Notes []Note `json:"notes,omitempty"`
	// Unrecorded lists the resources that need no change on the host, but
	// whose record an apply updates, such as with a new on_remove, or drops the
	// note of a trigger action that was owed to one that left the config, or of what
	// triggered it (state.State.Listed).
	Unrecorded []string `json:"unrecorded,omitempty"`
	// Forgotten lists what an apply forgot before it failed. No removal takes
	// it along, and an apply that finishes drops the note of it.
	Forgotten []string `json:"forgotten,omitempty"`
	// Clear is the plan with everything that is hidden here, for a person who
	// asked to see it (Engine.Reveal). It is in no JSON: neither a saved plan
	// nor a comparison has it.
	Clear *Plan `json:"-"`
	// names is for the apply that made the plan: links can change during it.
	names pathNames
}

// Err returns ErrUndecided with every problem, or nil without any.
func (p *Plan) Err() error {
	if len(p.Problems) == 0 {
		return nil
	}
	var b strings.Builder
	for _, pr := range p.Problems {
		fmt.Fprintf(&b, "\n\n%s: %s", pr.Address, pr.Message)
	}
	return fmt.Errorf("%w:%s", ErrUndecided, b.String())
}

// Empty reports whether the plan has no changes.
func (p *Plan) Empty() bool { return len(p.Changes) == 0 }

// Done reports whether an apply would do nothing, not even update the state.
func (p *Plan) Done() bool { return p.Empty() && len(p.Unrecorded)+len(p.Forgotten) == 0 }

// HasDrift reports whether anything was changed outside tend.
func (p *Plan) HasDrift() bool { return len(p.Drift) > 0 }

// Count returns how many changes have the action.
func (p *Plan) Count(a Action) int {
	n := 0
	for _, c := range p.Changes {
		if c.Action == a {
			n++
		}
	}
	return n
}

// item is one desired resource, decoded and refreshed.
type item struct {
	res     graph.Resource
	typ     *resource.Type
	spec    any
	stored  json.RawMessage // the spec as the state keeps it
	id      string
	live    map[string]any
	exists  bool
	unseen  bool           // when it does not exist: Read could not look
	unmet   resource.Unmet // when it does not exist
	desired map[string]any
	// rec is the record the resource goes on with (same ID), or the one it
	// replaces (another ID), or nil.
	rec *state.Record
	// depended is what rec depended on when the plan was made: the apply
	// updates rec.
	depended []string
	change   *Change
	// recreate: managed, but absent under the new spec, because it was
	// deleted by hand (a Create) or the spec changed (an Update). Create
	// makes it exist, and the record keeps its place in the order of
	// removal.
	recreate bool
	// repairs: the change puts back what someone deleted or changed by hand.
	repairs bool
	// setting: the spec sets a value the host always has. absent: it keeps
	// what is at its paths off the host.
	setting, absent bool
	// imp is the import that covers the resource, or nil; claim is set when
	// it takes over what a resource.Matcher type matched: the spec that
	// matched it, the item's own or its record's.
	// unmarked is set when that type matched anything, with an import or not.
	imp      *resource.Import
	claim    any
	unmarked bool
	// ownership is what the record gets, by what the plan saw. For one created
	// after deleteFirst was deleted, apply decides: what is left there then is
	// adopted.
	ownership state.Ownership
	// found is what the record gets instead when the plan saw nothing there
	// and Create does. What an earlier resource in the run brought into being,
	// such as a unit that a package installs, is tend's own. What the plan
	// could not look for (resource.Ctx.Unseen) is adopted, and a resource that
	// is made again stays what it was.
	found state.Ownership
	// takes holds the files that tend made through other records and that the
	// item makes its own (madeFilesOf).
	takes map[*state.Record][]string
	// movedFrom is the address of a record this resource takes over: same
	// type and identity, at an address that left the config or now has
	// another identity.
	movedFrom string
	// prior is a record of another type that manages the same path and
	// leaves the config: it is removed before this resource is created.
	prior *state.Record
	// paths are the host paths the resource manages.
	paths []string
	// there says that what it manages is on the host by now: it goes on with
	// its record, or was applied in this run.
	there bool
	// deleteFirst is a record that is removed before this resource is
	// created, right before unless another removal must wait for it: the
	// item's own old record, when its type deletes before it replaces
	// (resource.DeleteBeforeReplace), or prior.
	deleteFirst *state.Record
	// cleared: prior's removal deletes what is at its path now
	// (resource.Ctx.Cleared).
	cleared bool
	// settled holds the attributes the lifecycle ignores and the config did
	// not change, with their desired values: an update leaves them as they
	// are while it converges the others, its preview does not show them, and
	// a trigger's action leaves them too.
	settled map[string]any
	// at is the item's place in planned.items.
	at int
	// leaves: it stands for rec, which leaves (planned.leaving).
	leaves bool
	// batched: a resource.Batcher made it, or tried to.
	batched bool
	// oldGoes: its replacement deletes the old one from the host.
	oldGoes bool
	// reaches: the change is one of the host, which fires triggers, and not only
	// of what tend's records say, as when it adopts what is as it should be.
	reaches bool
	// due is what was owed to the resource when the plan was made, or nil.
	due *state.Due
	// listed is what triggered it as of the last apply, each also at the address
	// that the config has for it now (setListed), and listedActions what each fires.
	// An apply begins with writing these in rec (rehome), or in the state while the
	// item has no record (keepListed).
	listed        []string
	listedActions map[string]string
	// waits: what is due runs when every resource is done, and not at its turn
	// (dueLater). late is the change that runs its trigger action then, or nil.
	waits bool
	late  *Change
}

// continues reports whether the item goes on with a record of its own
// identity.
func (it *item) continues() bool { return it.rec != nil && it.rec.ID == it.id }

// read reads the item's resource as it is now.
func (it *item) read(c *resource.Ctx) (map[string]any, bool, error) {
	defer it.surveying(c)()
	return it.typ.Read(c, it.spec)
}

// surveying gives the operations of a resource.Surveyor on c what the lifecycle
// ignores, until done is called.
func (it *item) surveying(c *resource.Ctx) (done func()) {
	if !it.typ.Surveys() {
		return func() {}
	}
	c.Ignored = it.settled
	return func() { c.Ignored = nil }
}

// preview adds to the item's change what its type shows of it. unsettled says
// that something it depends on changes before it (resource.Ctx.Unsettled).
func (it *item) preview(c *resource.Ctx, unsettled bool) error {
	ch := it.change
	if ch == nil || ch.Action != Create && ch.Action != Update && ch.Action != Replace {
		return nil
	}
	c.Ignored, c.Cleared, c.Unsettled = it.settled, it.cleared, unsettled
	if ch.Action == Update && !it.recreate {
		c.Applied, _ = it.typ.Decode(it.rec.Spec)
		c.Recorded = it.rec.Observed
	}
	pv, err := it.typ.Preview(c, it.spec)
	c.Ignored, c.Cleared, c.Unsettled, c.Applied, c.Recorded = nil, false, false, nil, nil
	if err != nil {
		return fmt.Errorf("%s: %w", it.res.Address(), err)
	}
	ch.TextDiff, ch.Edits, ch.Sensitive, ch.Takes = pv.TextDiff, pv.Edits, pv.Sensitive, pv.Takes
	return nil
}

// key is the item's in state.State.Due.
func (it *item) key() string { return it.typ.Name + " " + it.id }

// planned is a plan plus what apply needs to execute it.
type planned struct {
	plan  *Plan
	items []*item // desired resources in dependency order
	// steps holds the records to remove, in order (deleteOrder): those of
	// steps[i] right before items[i], those of the step after the last item once
	// all are done, and those of one more after the trigger actions that run then.
	steps [][]*state.Record
	// clears maps a deleteFirst record to its item.
	clears  map[*state.Record]*item
	actions map[string]Action // delete/forget action per record key
	// decided reports whether the config says what happens to a record that
	// is removed.
	decided func(*state.Record) bool
	left    func(addr string) bool // whether the config has no resource at addr
	// dueToNone holds the keys of state.State.Due for what no item has.
	dueToNone []string
	// leaving stands for the records that no item goes on with, of types with a
	// trigger action.
	leaving []*item
	// kept holds records that are deleted, but stay in the state until the apply
	// ends (resource.Ctx.Left), or until an item has its turn (awaited).
	kept []*state.Record
	// turn is the item that an apply is at, and toRun has those whose trigger action
	// can still run: all of them, as it runs at the end for what changes after the
	// turn of one, and then those after the one it is at (lateOrder).
	turn  int
	toRun []*item
	// madeAt gives changing.made for the removal of a record at a turn.
	madeAt func(rec *state.Record, turn int) int
	// forgotten holds the paths of what the plan forgets, or an apply that
	// failed later did (state.State.Forgotten), by all their names: no removal
	// takes them along.
	forgotten []string
}

// holds reports whether a resource in the config has path on the host by
// now, by any path that leads there now. One that is absent has nothing there.
func (pl *planned) holds(path string) bool {
	real := resource.RealEntry(path)
	return slices.ContainsFunc(pl.items, func(it *item) bool {
		return it.there && !it.absent && slices.ContainsFunc(it.paths, func(p string) bool {
			return resource.SameName(filepath.Base(p), filepath.Base(real)) && resource.RealEntry(p) == real
		})
	})
}

func (e *Engine) plan(c *resource.Ctx, g *graph.Graph, st *state.State) (*planned, error) {
	if err := g.Validate(); err != nil {
		return nil, err
	}
	ordered, err := g.Order()
	if err != nil {
		return nil, err
	}
	// With one, the rest is not planned: it may depend on what cannot be here.
	if problems := e.misplaced(g, st); len(problems) > 0 {
		return &planned{plan: &Plan{Drift: []Drift{}, Changes: []Change{}, Problems: problems}}, nil
	}

	// Decode everything first: directories that purge need every managed
	// path before they are read.
	items := make([]*item, 0, len(ordered))
	c.Managed, c.Secret, c.Declared, c.Forgotten = map[string]bool{}, map[string]bool{}, map[string]any{}, map[string]bool{}
	c.Files, c.Ignoring = map[string][]byte{}, map[string]map[string]any{}
	// ids maps "<type> <id>" to the address that manages it: two resources
	// with one identity would rewrite each other on every apply.
	ids := map[string]string{}
	e.knowByAddress(g, st)
	e.nameRecords(g, st)
	e.setHolds(c, g, st)
	for _, r := range ordered {
		t, ok := e.Registry[r.Type]
		if !ok {
			return nil, fmt.Errorf("%s: unknown resource type %q", r.Address(), r.Type)
		}
		spec, err := decode(t, r)
		if err != nil {
			return nil, err
		}
		if err := checkTriggerActions(t, r); err != nil {
			return nil, fmt.Errorf("%s: %w", r.Address(), err)
		}
		it := &item{res: r, typ: t, spec: spec, id: identity(t, r.Address(), spec), rec: st.Resources[r.Address()]}
		e.nameHidden(t, r.Address(), r.Spec, r.Sensitive, it.id)
		if it.stored, err = t.Stored(c, r.Spec); err != nil {
			return nil, fmt.Errorf("%s: %w", r.Address(), err)
		}
		key := r.Type + " " + it.id
		if prev, ok := ids[key]; ok {
			return nil, fmt.Errorf("%s and %s both manage %s %q: keep one", prev, r.Address(), r.Type, it.id)
		}
		ids[key] = r.Address()
		c.Declared[key] = spec
		if content, attr := t.GivesContent(spec); attr != "" {
			c.Files[it.id] = content
		}
		it.setting, it.absent = t.IsSetting(c, spec), t.IsAbsent(spec)
		if it.paths, err = t.ManagedPaths(c, spec); err != nil {
			return nil, fmt.Errorf("%s: %w", r.Address(), err)
		}
		if t.ClaimsPath {
			it.paths = append(it.paths, it.id)
		}
		for _, p := range t.SecretPaths(c, spec) {
			c.Secret[p] = true
		}
		hideFiles(c, t, spec, r.Sensitive)
		items = append(items, it)
	}
	links := &planLinks{c: c, reg: e.Registry, items: items, st: st}
	if err := checkFiles(c, items, links); err != nil {
		return nil, err
	}
	if err := checkNeeds(items, ids); err != nil {
		return nil, err
	}

	byAddr := map[string]*item{}
	for _, it := range items {
		byAddr[it.res.Address()] = it
	}
	if err := setImports(g, st, items); err != nil {
		return nil, err
	}
	sameByAnotherPath(e.Registry, items, st, links)
	taken := takeOver(e.Registry, items, st)
	// Of two records of one identity, a resource goes on with one: the other
	// has nothing of its own to delete.
	double := map[*state.Record]bool{}
	for _, rec := range allRecords(st) {
		double[rec] = !taken[rec] && ids[rec.Type+" "+rec.ID] != ""
	}
	// moved has, by each of the graph.Names of an address, where the config has what
	// was there: under a new address, or as a resource of another type at its path.
	moved := map[string][]string{}
	for _, it := range items {
		from := it.movedFrom
		if it.prior != nil {
			from = it.prior.Address
		}
		if from == "" {
			continue
		}
		for _, n := range graph.Names(from) {
			moved[n] = append(moved[n], it.res.Address())
		}
	}
	for _, it := range items {
		it.setListed(st.Listed[it.res.Address()], moved)
	}
	dueToNone := setDue(items, st, moved)
	names := e.pathNames(c, items, st)
	if err := checkAbsent(items, names); err != nil {
		return nil, err
	}
	for _, it := range items {
		it.there = it.continues()
		if it.rec != nil {
			it.depended = it.rec.DependsOn
		}
		if it.typ.ClaimsPath {
			for _, p := range names.of(it.id) {
				c.Declared[it.res.Type+" "+p] = it.spec
			}
		}
	}
	// onRemove is the on_remove that decides about a record whose resource
	// is removed or replaced: the config's, in the resource itself or a
	// removed block, before the one it had at the last apply
	// (graph.RemovalRules).
	rules := g.RemovalRules()
	onRemove := func(rec *state.Record) string {
		if double[rec] {
			return graph.OnRemoveForget
		}
		if it := byAddr[rec.Address]; it != nil {
			return it.res.Lifecycle.OnRemove
		}
		return rules.OnRemove(rec.Address, rec.Lifecycle.OnRemove)
	}
	forgets := func(rec *state.Record) bool { return onRemove(rec) == graph.OnRemoveForget }
	// earlier holds what an apply that failed forgot, and nothing manages again.
	earlier := e.stillForgotten(items, st, names)
	// What is forgotten stays on the host: no removal takes it along. A setting
	// keeps no object, but the files it wrote stay. The removal of a path in
	// holds, as resolved, keeps that path for what is forgotten there or in it.
	// What is forgotten stays where it was made: a link on the way to its path
	// can lead elsewhere since, as when a failed apply moved it.
	forgotten, holds := map[string]bool{}, map[string]bool{}
	leave := slices.DeleteFunc(allRecords(st), func(rec *state.Record) bool { return !forgets(rec) || ids[rec.Type+" "+rec.ID] != "" })
	for _, rec := range append(leave, earlier...) {
		t, ok := e.Registry[rec.Type]
		if !ok || e.wasAbsent(rec) {
			continue
		}
		for _, p := range madePaths(c, t, rec) {
			if _, err := os.Lstat(p); errors.Is(err, fs.ErrNotExist) {
				continue
			}
			// A resource that is to be absent above it would not let it stay.
			if t.ClaimsPath && forgets(rec) {
				for _, it := range items {
					if it.absent && names.within(p, it.id) {
						return nil, fmt.Errorf("%s keeps %s absent, but %s leaves %s on the host (on_remove = \"forget\"): delete that too, or drop %s", it.res.Address(), it.id, rec.Address, p, it.res.Address())
					}
				}
			}
			names.mark(forgotten, p)
			for dir := names.real[p]; dir != "/" && !holds[dir]; dir = filepath.Dir(dir) {
				holds[dir] = true
			}
		}
		key := rec.Type + " " + rec.ID
		if spec, err := t.Decode(rec.Spec); err == nil && c.Declared[key] == nil && !t.IsSetting(c, spec) {
			c.Declared[key], c.Forgotten[key] = spec, true
		}
	}
	// A path whose record leaves the config, and whose removal deletes it, is
	// left to that record: a purging directory must not delete it too. A
	// path that is forgotten is not managed: the record runs first, then the
	// purge deletes what it left, in the same apply. Nor is one whose removal
	// keeps it (holds). A path only records leaving the config hold is also in
	// c.Leaving: their removal deletes it, so it keeps no directory above it in
	// place. One that the type leaves there (resource.Deleter) is in c.Leaving
	// alone when its record goes before all items (goesFirst), so that the purge
	// deletes what is left of it. Otherwise the purge could come first, and delete
	// what the record's removal needs, or one before it: it leaves the path to the
	// next apply. That keeps only the path itself: a directory above it that
	// nothing manages is still purged with all that is in it.
	// Records an item goes on with have its path, so they add nothing,
	// and neither does one that kept its path clear: its removal deletes
	// nothing.
	c.Leaving, c.Absent, c.Removing = map[string]bool{}, map[string]bool{}, map[string]any{}
	before := sync.OnceValue(func() map[*state.Record][]*state.Record {
		goesOn := func(rec *state.Record) bool { return taken[rec] && ids[rec.Type+" "+rec.ID] != "" }
		return removedBefore(c, slices.DeleteFunc(allRecords(st), goesOn), e.Registry)
	})
	// goesFirst reports whether rec is removed before every item, whatever those
	// find on the host. A replaced record is not, nor one of an earlier apply, a
	// prior or one of a resource.DeleteLast type. One that claims no path may have
	// to wait for its tool (waitsForRepair), or for what keeps its file off the host
	// (clearedBy), unless it is forgotten. What is removed after any of these waits
	// with it.
	first := map[*state.Record]bool{}
	var goesFirst func(rec *state.Record) bool
	goesFirst = func(rec *state.Record) bool {
		if _, ok := first[rec]; !ok {
			first[rec] = false // a cycle ends here
			t := e.Registry[rec.Type]
			first[rec] = t != nil && (t.ClaimsPath || forgets(rec)) && !t.DeletesLast() && !taken[rec] &&
				byAddr[rec.Address] == nil && st.Resources[rec.Address] == rec &&
				!slices.ContainsFunc(before()[rec], func(other *state.Record) bool { return !goesFirst(other) })
		}
		return first[rec]
	}
	for _, it := range items {
		for _, p := range it.paths {
			names.mark(c.Managed, p)
			if it.absent {
				names.mark(c.Absent, p)
			}
		}
	}
	for _, rec := range allRecords(st) {
		t, ok := e.Registry[rec.Type]
		if key := rec.Type + " " + rec.ID; ok && !forgets(rec) && ids[key] == "" {
			if spec, err := t.Decode(rec.Spec); err == nil && !t.IsSetting(c, spec) {
				c.Removing[key] = spec
			}
		}
		if !ok || !t.ClaimsPath || forgets(rec) || e.wasAbsent(rec) || c.Managed[rec.ID] || holds[names.records[rec]] {
			continue
		}
		names.mark(c.Leaving, rec.ID)
		if deletes, err := t.Deletes(c, rec); err == nil && !deletes && goesFirst(rec) {
			continue
		}
		names.mark(c.Managed, rec.ID)
	}
	// What a spec hid when it was last applied is on the host until the
	// next apply, which the plan's diffs show: it stays hidden while its
	// record leaves the config, is replaced, or stops hiding it.
	//
	// kept holds the paths the records hold that no resource in the config
	// manages, or only one of another type, or one that is to be absent now: a
	// path of a record leaving the config, or one a spec kept until now. The
	// last apply managed them, so drift is read as if it still did (readSince);
	// declared is what c.Declared lacks of it.
	kept, declared := map[string]bool{}, map[string]any{}
	now := sensitiveNow(g)
	for _, rec := range append(allRecords(st), st.Forgotten...) {
		t, ok := e.Registry[rec.Type]
		if !ok {
			continue
		}
		var paths []string
		if t.ClaimsPath {
			paths = append(paths, rec.ID)
		}
		key := rec.Type + " " + rec.ID
		left := c.Declared[key] == nil
		if spec, err := t.Decode(rec.Spec); err == nil {
			if left {
				declared[key] = spec
			}
			for _, p := range t.SecretPaths(c, spec) {
				c.Secret[p] = true
			}
			hideFiles(c, t, spec, slices.Concat(rec.Sensitive, now[rec.Address]))
			kp, _ := t.ManagedPaths(c, spec)
			paths = append(paths, kp...)
		}
		for _, p := range paths {
			if left || !c.Managed[p] || c.Absent[p] && !e.wasAbsent(rec) {
				names.mark(kept, p)
			}
		}
	}

	for _, it := range items {
		holdFiles(c, it.typ, it.spec, it.id)
	}
	for _, rec := range allRecords(st) {
		if t, ok := e.Registry[rec.Type]; ok {
			if spec, err := t.Decode(rec.Spec); err == nil {
				holdFiles(c, t, spec, rec.ID)
			}
		}
	}

	// refiller returns the first resource in the config that puts its own back
	// at path once that is clear, or -1.
	refiller := func(path string) int {
		return slices.IndexFunc(items, func(it *item) bool {
			return it.typ.Refills() && slices.ContainsFunc(names.of(path), func(p string) bool { return strings.HasPrefix(p, it.id+"/") })
		})
	}

	fileRecords := sync.OnceValue(func() map[string][]*state.Record { return e.fileRecords(c, st) })
	// made returns the records of file when tend made it, and does not forget it
	// now: each of them says so.
	made := func(file string) []*state.Record {
		recs := fileRecords()[file]
		if slices.ContainsFunc(recs, func(rec *state.Record) bool { return forgets(rec) || !e.madeFile(c, rec) }) {
			return nil
		}
		return recs
	}

	if c.Reveal {
		c.Secret = map[string]bool{}
	}
	p := &Plan{Drift: []Drift{}, Changes: []Change{}, names: names}
	for _, it := range items {
		if err := c.Err(); err != nil {
			return nil, err
		}
		addr := it.res.Address()
		// A path held until now by a record of another type, which leaves
		// the config: that record goes first. When its removal deletes the
		// path, what is there now, of the other type, is not read: it will
		// be gone, unless something forgotten keeps it.
		prior := it.prior
		if it.typ.Surveys() && it.continues() { // its Read needs to know
			if it.desired, err = it.typ.Desired(c, it.spec); err != nil {
				return nil, fmt.Errorf("%s: %w", addr, err)
			}
			it.settle()
		}
		deletes := prior != nil && !forgets(prior) && !e.wasAbsent(prior)
		keeps := deletes && holds[names.records[prior]]
		it.cleared = deletes && !keeps
		if it.cleared {
			it.live, it.exists, c.Unseen = nil, false, false
		} else if it.live, it.exists, err = it.read(c); err != nil {
			if keeps {
				err = fmt.Errorf("%w: %s leaves the config, but what is forgotten in %s keeps it", err, prior.Address, prior.ID)
			}
			return nil, fmt.Errorf("%s: read: %w", addr, err)
		}
		it.unseen, it.unmet = !it.exists && c.Unseen, c.Unmet
		if !it.exists {
			if err := match(c, it, p); err != nil {
				return nil, fmt.Errorf("%s: %w", addr, err)
			}
		}
		it.desired, err = it.typ.Desired(c, it.spec)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", addr, err)
		}
		base := Change{Address: addr, Type: it.res.Type, ID: it.id, Setting: it.setting, Absent: it.absent}
		shown := func(o map[string]any) map[string]any { return it.typ.Conceal(c, it.spec, it.spec, o) }
		// Only what is there and found by its ID is adopted; an import, or
		// tend's own mark on what a Matcher type manages, makes it owned. So is
		// a file that tend made through another resource, for one that is new
		// or was a setting until now.
		adopts := it.exists && !it.setting && !it.typ.NeedsImport()
		imports := it.exists && !it.setting && it.imp != nil
		wasSetting := it.continues() && e.isSetting(c, it.rec)
		if adopts && (!it.continues() || wasSetting) {
			ours := made
			if wasSetting {
				// The files are also tend's when removing the setting would have
				// deleted them, as a unit file whose unit_file left the config and is
				// back now. A resource that had them in between made them too: its
				// record is taken over like any other.
				leaves, err := e.leavesValue(names.without(c, it.paths), it.rec)
				if err != nil {
					return nil, err
				}
				if !leaves {
					ours = func(file string) []*state.Record { return append(slices.Clone(made(file)), it.rec) }
				}
			}
			it.takes = madeFilesOf(c, it, links, ours)
		}
		it.ownership, it.found = state.Owned, state.Owned
		if adopts && !imports && it.takes == nil {
			it.ownership = state.Adopted
		}
		if it.unseen && !it.setting && !it.typ.NeedsImport() && it.imp == nil {
			it.found = state.Adopted
		}

		switch {
		case it.rec == nil:
			ch := base
			ch.Action, ch.Adopt, ch.Import = Create, it.ownership == state.Adopted, imports
			ch.Diff = diff(shown(it.live), shown(it.desired), nil)
			it.change = &ch
		case it.rec.ID != it.id:
			ch := base
			ch.Action, ch.OldID = Replace, e.shownRecord(c, it.typ, it.rec)
			ch.Adopt, ch.Import = it.ownership == state.Adopted, imports
			ch.Diff = diff(shown(it.live), shown(it.desired), nil)
			it.change = &ch
			// Old and new identities that can overlap on the host: the old
			// record goes first, so the new resource takes the host as the
			// old one leaves it instead of adopting tend's own change.
			if it.typ.DeletesBeforeReplace() {
				it.deleteFirst, taken[it.rec] = it.rec, true
			}
		default:
			lc := it.res.Lifecycle
			// The record goes on as it is, but for one an import makes
			// tend's own, one tend makes again, and one that was a setting
			// until now, whose ownership begins here.
			adopting := it.ownership == state.Adopted && wasSetting
			importing := it.claim != nil || (imports && it.rec.Ownership == state.Adopted)
			if !it.setting && !wasSetting && !importing {
				it.found = it.rec.Ownership
				if it.exists {
					it.ownership = it.rec.Ownership
				}
			}
			was, now, existed, unseen, unmet := readSince(c, it, kept, declared)
			if !it.exists && !existed {
				d := Drift{Address: addr, ID: it.id, Gone: true, Reason: unmet.Now, Printed: e.printed(c, it, unmet.Printed, c.Reveal)}
				if unseen {
					d.Gone, d.Reason = false, unread(unmet)
				}
				p.Drift = append(p.Drift, d)
				ch := base
				ch.Action = Create
				ch.Diff = diff(nil, shown(it.desired), nil)
				it.change, it.recreate, it.repairs = &ch, true, true
				break
			}
			drift := diff(was, now, lc.Ignores)
			if len(drift) > 0 {
				p.Drift = append(p.Drift, Drift{Address: addr, ID: it.id, Diff: drift})
			}
			if !it.exists {
				// It exists under the spec of the last apply: the new spec,
				// not a change outside tend, makes it read as absent, as
				// when absent is switched off. Create makes it exist.
				ch := base
				ch.Action = Update
				ch.Diff = diff(nil, shown(it.desired), nil)
				it.change, it.recreate, it.repairs = &ch, true, len(drift) > 0
				break
			}
			// An ignored attribute is still changed when the config changed
			// it.
			if d := diff(shown(it.live), shown(it.desired), it.ignores); len(d) > 0 {
				ch := base
				ch.Action, ch.Diff = Update, d
				it.change, it.repairs = &ch, len(drift) > 0
				if it.absent && !e.wasAbsent(it.rec) && it.rec.Lifecycle.PreventDestroy {
					return nil, fmt.Errorf("%s: absent deletes %s, and it has prevent_destroy: apply the config without prevent_destroy first", addr, it.id)
				}
			}
			it.settle()
			c.Ignoring[it.key()] = it.settled
			if _, attr := it.typ.GivesContent(it.spec); attr != "" && it.ignores(attr) {
				delete(c.Files, it.id) // it keeps what it holds on the host
			}
			if importing && it.change == nil {
				ch := base
				ch.Action = Import
				it.change = &ch
			}
			if it.change != nil {
				it.change.Adopt, it.change.Import = adopting, importing
			}
		}

		if ds := specChange(it); len(ds) > 0 {
			if it.change == nil {
				ch := base
				ch.Action, ch.Recorded = Update, true
				it.change = &ch
			}
			it.change.Diff = append(it.change.Diff, ds...)
		}

		done := it.surveying(c)
		notes, err := it.typ.Survey(c, it.spec)
		done()
		if err != nil {
			return nil, fmt.Errorf("%s: read: %w", addr, err)
		}
		for _, n := range notes {
			p.Notes = append(p.Notes, Note{Address: addr, Message: n})
		}
		if it.movedFrom != "" {
			if it.change == nil {
				it.change = &Change{Address: addr, Type: it.res.Type, ID: it.id, Action: Move}
			}
			it.change.MovedFrom = it.movedFrom
		}
		// The prior record of the path goes first: before every item when
		// one of them puts its own back there, else just before this one.
		if prior != nil && refiller(prior.ID) >= 0 {
			delete(taken, prior)
		} else if prior != nil {
			it.deleteFirst = prior
		}
	}

	actions := map[string]Action{}
	// decide says what happens to rec: a resource tend adopted is only
	// deleted when something says so.
	decide := func(rec *state.Record) (Change, error) {
		ch := Change{Address: rec.Address, Type: rec.Type, ID: rec.ID, Action: Delete,
			Ownership: rec.Ownership, Setting: e.isSetting(c, rec)}
		if t, ok := e.Registry[rec.Type]; ok {
			ch.ID = e.shownRecord(c, t, rec)
		}
		on := onRemove(rec)
		if on != graph.OnRemoveForget {
			var err error
			if ch.Setting, err = e.leavesValue(c, rec); err != nil {
				return ch, err
			}
		}
		switch {
		case on == graph.OnRemoveForget:
			ch.Action = Forget
		case ch.Setting:
			ch.Ownership = ""
		case rec.Lifecycle.PreventDestroy && byAddr[rec.Address] != nil:
			return ch, fmt.Errorf("%s: replacing %s needs deleting it, and it has prevent_destroy", rec.Address, rec.ID)
		case rec.Lifecycle.PreventDestroy:
			return ch, fmt.Errorf("%s: removed from config, but it has prevent_destroy", rec.Address)
		case rec.Ownership == state.Adopted && on == "":
			ch.Action = Undecided
			p.Problems = append(p.Problems, Problem{Address: rec.Address, Message: undecided(rec, byAddr[rec.Address] != nil)})
		}
		actions[recKey(rec)] = ch.Action
		if it := byAddr[rec.Address]; it != nil && it.rec == rec && it.change != nil {
			it.change.OldAction, it.change.OldSetting = ch.Action, ch.Setting
		}
		return ch, nil
	}

	// Records that leave the config are deleted first, so what replaces
	// them finds the host clear and a resource they triggered reacts to
	// their removal; those of a resource.DeleteLast type go last, below,
	// with what they depend on. Replaced records, and records deposed by an
	// interrupted run, are deleted last, once their replacements exist; but
	// one that triggers an item goes before that item, whose action must not
	// find the old beside the new. A replaced path that is forgotten goes
	// first, as a record leaving the config does, so a purging directory
	// removes what it leaves in the same apply, and so do a replaced path
	// under a resource that puts its own back there (resource.Refiller) and
	// one that a record going first must wait for (deleteOrder). A deleteFirst
	// record goes right before the item it makes way for, and a path under a
	// resource.Redirector's before that leads elsewhere.
	orphan := map[*state.Record]bool{}
	for addr, rec := range st.Resources {
		orphan[rec] = byAddr[addr] == nil && !taken[rec]
	}
	clears := map[*state.Record]*item{}
	for _, it := range items {
		if it.deleteFirst != nil {
			clears[it.deleteFirst] = it
		}
	}
	claims := func(rec *state.Record) bool {
		t := e.Registry[rec.Type]
		return t != nil && t.ClaimsPath
	}
	last := len(items)
	// clearedBy maps a record that manages a part of a file, not one that writes
	// it whole, to the item that keeps the file off the host.
	clearedBy := map[*state.Record]*item{}
	absent := map[string]*item{} // by each such file, as resolved
	for _, it := range items {
		if it.absent {
			files, _ := it.typ.OwnedFiles(c, it.spec) // an error failed checkFiles
			for _, f := range files {
				absent[names.real[f]] = it
			}
		}
	}
	for _, rec := range allRecords(st) {
		t := e.Registry[rec.Type]
		if len(absent) == 0 || t == nil || claims(rec) || forgets(rec) {
			continue
		}
		for _, p := range recordPaths(c, t, rec) {
			file := names.real[p]
			if it := absent[file]; it != nil && !slices.Contains(fileRecords()[file], rec) {
				clearedBy[rec] = it
			}
		}
	}
	// arrange gives the steps of the removals (deleteOrder), for the items in
	// the order they are in, and pairs of items, sorted, of which the first
	// should come after the second: a removal goes before the first, or would,
	// and waits for the second.
	//
	// A record of a resource.DeleteLast type that leaves the config waits
	// for the items, which may still use it. One that an item lists in
	// triggered_by, now or at the last apply, goes before that item, whose
	// trigger reacts to its removal, and a path that is refilled before the
	// item that does so. A replaced or deposed record that an item after its
	// replacement lists goes before that item too, unless the item may have to
	// let go of it first (resource.DeleteUnused, resource.DeleteLast): then it
	// stays until the end. One that depends on what someone deleted or changed
	// by hand waits until the items have put that back: its removal may need
	// it, as a cron_job's needs crontab.
	//
	// A part of a file goes right before the item that keeps the file off the host,
	// unless it is replaced and stays until the end. One that leaves the config goes
	// no sooner for a trigger, and neither does that item: what comes before it may
	// have to take over from the part first, as another way to log in does from a key.
	// The action of an item that had its turn by then runs at the end.
	arrange := func() (steps [][]*state.Record, behind [][2]int) {
		leave := map[*state.Record]removal{}
		for i, it := range items {
			if it.deleteFirst != nil {
				leave[it.deleteFirst] = removal{at: i, by: i, ready: i + 1, clears: true}
			}
		}
		repaired := waitsForRepair(items, st)
		waits := func(rec *state.Record) int {
			if claims(rec) || forgets(rec) {
				return 0 // neither removing a path nor forgetting takes a tool
			}
			return max(repaired(rec), slices.Index(items, clearedBy[rec])+1)
		}
		// untilFile gives the place of the last absent file whose turn rec waits for,
		// as a part of it (clearedBy) or as what is removed after one, or -1.
		until := map[*state.Record]int{}
		var untilFile func(rec *state.Record) int
		untilFile = func(rec *state.Record) int {
			if _, ok := until[rec]; !ok {
				until[rec] = slices.Index(items, clearedBy[rec]) // a cycle ends here
				for _, other := range before()[rec] {
					until[rec] = max(until[rec], untilFile(other))
				}
			}
			return until[rec]
		}
		for _, rec := range allRecords(st) {
			if taken[rec] {
				continue
			}
			t := e.Registry[rec.Type]
			lasts := t != nil && t.DeletesLast()
			start := slices.Index(items, byAddr[rec.Address]) + 1 // after its replacement, or 0
			var triggers []int
			for i, names := start, graph.Names(rec.Address); i < last; i++ {
				if items[i].lists(names) {
					triggers = append(triggers, i)
				}
			}
			rm := removal{at: last, from: waits(rec), by: last}
			switch {
			case forgets(rec): // it stays on the host
			case lasts || t != nil && t.DeletesUnused() && !orphan[rec]:
				rm.ready = last + 1
			default:
				rm.ready = max(start, rm.from)
			}
			if claims(rec) && forgets(rec) {
				rm.at = 0
			}
			if i := refiller(rec.ID); claims(rec) && i >= 0 {
				rm.at, rm.by = 0, i
				// The item that takes its path can come sooner.
				if i := slices.IndexFunc(items, func(it *item) bool { return it.prior == rec }); i >= 0 {
					rm.by = min(rm.by, i)
				}
			}
			if orphan[rec] {
				if lasts {
					rm.from = last
				} else {
					rm.at = 0
				}
				if len(triggers) > 0 {
					rm.by = min(rm.by, max(triggers[0], untilFile(rec)))
				}
			} else {
				rm.triggers = triggers
			}
			if clearedBy[rec] != nil && (orphan[rec] || rm.ready <= last) {
				rm.by = untilFile(rec)
			}
			leave[rec] = rm
		}
		// A path that a link leads elsewhere from now on, or that is in a
		// directory to be absent, is removed while it is still the one it was.
		// A link changed by hand is put back first.
		for i, it := range items {
			if !it.typ.Redirects() && !it.absent || it.continues() && reflect.DeepEqual(it.desired, it.rec.Observed) {
				continue
			}
			link := resource.RealEntry(it.id)
			for rec, rm := range leave {
				if !forgets(rec) && slices.ContainsFunc(recordPaths(c, e.Registry[rec.Type], rec), func(p string) bool {
					return strings.HasPrefix(p, it.id+"/") || slices.Contains(resource.Links(filepath.Dir(p)), link)
				}) {
					rm.by = min(rm.by, i)
					leave[rec] = rm
				}
			}
		}
		steps, behind = deleteOrder(c, leave, last, e.Registry)
		for i, recs := range steps[:last] {
			for _, rec := range recs {
				if n := waits(rec); n > i+1 {
					behind = append(behind, [2]int{i, n - 1})
				}
			}
		}
		slices.SortFunc(behind, func(a, b [2]int) int { return cmp.Or(a[0]-b[0], a[1]-b[1]) })
		return steps, slices.Compact(behind)
	}
	steps, behind := arrange()
	after := map[string][]string{}
	for putBehind(g, items, behind, after) {
		if items, err = reorder(g, byAddr, after); err != nil {
			return nil, err
		}
		steps, behind = arrange()
	}
	// announced reports whether a replace change announces the removal of
	// rec: the item's own record, replaced.
	announced := func(rec *state.Record) bool {
		it, ok := byAddr[rec.Address]
		return ok && it.rec == rec
	}
	// Decided before the items' changes are listed: a replace says what
	// happens to the old one.
	removals := map[*state.Record]Change{}
	for _, rec := range slices.Concat(steps...) {
		ch, err := decide(rec)
		if err != nil {
			return nil, err
		}
		removals[rec] = ch
	}
	announce := func(recs []*state.Record) {
		for _, rec := range recs {
			if !announced(rec) {
				p.Changes = append(p.Changes, removals[rec])
			}
		}
	}

	// Triggers fire when a resource they list, now or at the last apply, is
	// created, updated, replaced, triggered or deleted on the host, and for what is
	// due since an earlier apply. What changes before their turn fires them then.
	// One that they no longer list can change after it, as nothing orders the two
	// any more: that fires them once every resource is done.
	changed := changes{}
	left := func(addr string) bool { return byAddr[addr] == nil }
	var leaving []*item
	for _, rec := range allRecords(st) {
		if t := e.Registry[rec.Type]; t != nil && t.Triggerable() && ids[rec.Type+" "+rec.ID] == "" {
			it := &item{typ: t, id: rec.ID, rec: rec, leaves: true}
			it.setListed(state.Triggers{}, moved)
			leaving = append(leaving, it)
		}
	}
	// deletes reports whether the removal of rec deletes something: what is
	// gone already changes nothing. It matters only for what triggers.
	deletes := func(rec *state.Record) bool {
		names := graph.Names(rec.Address)
		if removals[rec].Action != Delete || !slices.ContainsFunc(items, func(it *item) bool { return it.lists(names) }) {
			return false
		}
		t, ok := e.Registry[rec.Type]
		if !ok {
			return true
		}
		now := see(c, t, rec.Spec)
		return !e.wasAbsent(rec) && (now.exists || !now.known)
	}
	for _, it := range items {
		if it.change != nil && it.change.Recorded && undoneBefore(it, removals) {
			it.change.Recorded, it.recreate = false, true
		}
	}
	unsettled := map[string]bool{} // what depends on a change, by each of its graph.Names
	for i, it := range items {
		it.at = i
	}
	// held has the records of the last step that an action may have to let go of
	// first (resource.DeleteUnused, resource.DeleteLast), and those that go after one.
	held := map[*state.Record]bool{}
	for _, rec := range steps[last] {
		t := e.Registry[rec.Type]
		held[rec] = t != nil && (t.DeletesUnused() || t.DeletesLast()) ||
			slices.ContainsFunc(before()[rec], func(other *state.Record) bool { return held[other] })
	}
	// madeAt returns changing.made for the removal of rec at a step. One that makes
	// way for a resource of another type is not replaced, though its address can
	// have another resource now. One that is held fires no action again.
	madeAt := func(rec *state.Record, step int) int {
		it, cleared := byAddr[rec.Address], clears[rec]
		switch {
		case held[rec]:
			return 0
		case it == nil || cleared != nil && cleared.prior == rec:
			return step
		}
		return min(it.at, step)
	}
	remove := func(step int) {
		for _, rec := range steps[step] {
			// An absent file that had its turn took its parts along.
			if it := clearedBy[rec]; (it == nil || it.at >= step) && deletes(rec) {
				changed.add(changing{rec.Address, step, madeAt(rec, step)})
			}
		}
	}
	for i, it := range items {
		remove(i)
		if ch := it.change; ch != nil && ch.Action == Replace && !ch.OldSetting {
			it.oldGoes = deletes(it.rec)
		}
		if it.reaches = it.changesHost(); it.reaches {
			changed.add(changing{it.res.Address(), i, i})
		}
	}
	remove(last)
	for i, it := range items {
		if it.fire(changed, left) && !it.reaches {
			changed.add(changing{it.res.Address(), i, i})
		}
		follows := slices.ContainsFunc(deps(it.res), func(d string) bool {
			return unsettled[d] || slices.ContainsFunc(changed[d], func(ch changing) bool { return ch.at <= i })
		})
		if follows {
			for _, n := range graph.Names(it.res.Address()) {
				unsettled[n] = true
			}
		}
		if err := it.preview(c, follows); err != nil {
			return nil, err
		}
	}
	late, err := lateOrder(g, items, func(it *item) bool { return it.firesLate(changed) })
	if err != nil {
		return nil, err
	}
	ran := changes{}
	for _, it := range late {
		if it.fireLate(changed, ran, left) {
			ran.add(changing{it.res.Address(), last, last})
		}
	}
	steps = append(steps, nil)
	if len(ran) > 0 {
		steps[last+1] = slices.DeleteFunc(slices.Clone(steps[last]), func(rec *state.Record) bool { return !held[rec] })
		steps[last] = slices.DeleteFunc(steps[last], func(rec *state.Record) bool { return held[rec] })
	}

	for i, it := range items {
		announce(steps[i])
		if it.change != nil {
			p.Changes = append(p.Changes, *it.change)
			continue
		}
		_, changed, err := refreshed(it)
		if err != nil {
			return nil, err
		}
		if changed && it.late == nil {
			p.Unrecorded = append(p.Unrecorded, it.res.Address())
		}
	}
	announce(steps[last])
	for _, it := range late {
		if it.late != nil {
			p.Changes = append(p.Changes, *it.late)
		}
	}
	announce(steps[last+1])
	noted := map[string]bool{} // what the state notes for resources that no item is
	for _, to := range dueToNone {
		noted[st.Due[to].Address] = true
	}
	for addr := range st.Listed {
		if left(addr) {
			noted[addr] = true
		}
	}
	for _, addr := range slices.Sorted(maps.Keys(noted)) {
		if !slices.ContainsFunc(p.Changes, func(c Change) bool { return c.Address == addr }) {
			p.Unrecorded = append(p.Unrecorded, addr)
		}
	}
	for _, rec := range earlier {
		p.Forgotten = append(p.Forgotten, rec.Address)
	}

	pl := &planned{plan: p, items: items, toRun: items, madeAt: madeAt, left: left, leaving: leaving, dueToNone: dueToNone, steps: steps, clears: clears, actions: actions, decided: func(rec *state.Record) bool { return onRemove(rec) != "" }, forgotten: slices.Sorted(maps.Keys(forgotten))}
	if err := e.checkRemovals(c, pl); err != nil {
		return nil, err
	}
	if !c.Reveal {
		if err := e.hide(c, pl, st); err != nil {
			return nil, err
		}
	}
	return pl, nil
}

// changes holds the resources that change, by each of their graph.Names.
type changes map[string][]changing

// changing is a resource that changes at the turn of the item at, or right before
// it. What replaced a removed one was made at the turn of made, and fired what
// comes between the two; for any other change, made is at.
type changing struct {
	addr     string
	at, made int
}

// late reports whether the change comes after the turn of the item, whose trigger
// action then runs once every resource is done.
func (ch changing) late(it *item) bool { return it.at < ch.made }

func (c changes) add(ch changing) {
	for _, n := range graph.Names(ch.addr) {
		c[n] = append(c[n], ch)
	}
}

// changesHost reports whether the change that is planned for the item is one of
// the host. One that adopts what is as it should be is not, and a replacement
// that finds the new resource so is only when it deletes the old one.
func (it *item) changesHost() bool {
	if it.change == nil {
		return false
	}
	switch it.change.Action {
	case Create, Replace:
		return !it.exists || len(diff(it.live, it.desired, nil)) > 0 || it.oldGoes
	case Update:
		return !it.change.Recorded
	}
	return false
}

// setDue gives each item what the state says is owed to it, by its type and ID.
// What is owed to a resource that no item is goes to the item at its address,
// if that is new there or replaces it: the config can have named the wrong one
// before. A source that the config has elsewhere now (moved) counts there. It
// returns the keys of what stays as it is: no item has it, or it is still on the
// host.
func setDue(items []*item, st *state.State, moved map[string][]string) (none []string) {
	recorded := map[string]bool{}
	for _, rec := range allRecords(st) {
		recorded[rec.Type+" "+rec.ID] = true
	}
	for _, to := range slices.Sorted(maps.Keys(st.Due)) {
		due := st.Due[to]
		i := slices.IndexFunc(items, func(it *item) bool { return it.key() == to })
		if i < 0 {
			i = slices.IndexFunc(items, func(it *item) bool {
				return it.res.Address() == due.Address && !it.continues() && strings.HasPrefix(to, it.res.Type+" ")
			})
			if i < 0 || recorded[to] {
				none = append(none, to)
			}
			if i < 0 {
				continue
			}
		}
		it := items[i]
		if it.due == nil {
			it.due = &state.Due{Address: it.res.Address(), By: map[string]state.Owed{}}
		}
		for src, owed := range due.By {
			if to := moved[src]; len(to) > 0 {
				src = to[0]
			}
			if was, ok := it.due.By[src]; ok {
				if owed.Action = it.typ.StrongestAction(was.Action, owed.Action); was.Since.Before(owed.Since) {
					owed.Since = was.Since
				}
			}
			it.due.By[src] = owed
		}
	}
	return none
}

// setListed sets listed and listedActions from the item's record and from what
// applies that failed before it had one kept (state.State.Listed). A source that the
// config has elsewhere now (moved) counts there as well.
func (it *item) setListed(kept state.Triggers, moved map[string][]string) {
	by, actions := kept.By, kept.Actions
	if it.rec != nil {
		by, actions = alsoListed(it.rec.TriggeredBy, it.rec.TriggerActions, by, actions)
	}
	it.listed, it.listedActions = slices.Clip(by), maps.Clone(actions)
	for _, name := range by {
		action, named := actions[name]
		for _, to := range moved[name] {
			if !slices.Contains(it.listed, to) {
				it.listed = append(it.listed, to)
			}
			if was, ok := it.listedActions[to]; ok {
				it.listedActions[to] = it.typ.StrongestAction(was, action)
			} else if named {
				it.listedActions[to] = action
			}
		}
	}
}

// holdsAny reports whether sources, of a triggered_by, has one of names.
func holdsAny(sources, names []string) bool {
	return slices.ContainsFunc(names, func(n string) bool { return slices.Contains(sources, n) })
}

// lists reports whether a change of the resource with these graph.Names
// triggers the item: it is in triggered_by, now or at the last apply.
func (it *item) lists(names []string) bool {
	return it.typ.Triggerable() && (holdsAny(it.res.TriggeredBy, names) || holdsAny(it.listed, names))
}

// heard returns the addresses in changed that the item lists in triggered_by, now
// or at the last apply, of the changes for which fires holds.
func (it *item) heard(changed changes, fires func(changing) bool) []string {
	var by []string
	seen := map[string]bool{}
	for _, name := range slices.Concat(it.res.TriggeredBy, it.listed) {
		from := len(by)
		for _, ch := range changed[name] {
			if !seen[ch.addr] && fires(ch) {
				seen[ch.addr], by = true, append(by, ch.addr)
			}
		}
		slices.Sort(by[from:])
	}
	return by
}

// fire makes the item's change run its trigger action, and reports whether it
// does: for what it lists and changed holds before or at its turn, and for what
// is due since an earlier apply, unless that waits. A resource that is not on the
// host yet starts with what these hold now, unless something else starts it
// before its turn: then only the apply says so.
func (it *item) fire(changed changes, left func(addr string) bool) bool {
	if !it.typ.Triggerable() {
		return false
	}
	if it.waits = it.dueLater(changed); it.waits || it.starts() {
		return false
	}
	by := it.heard(changed, func(ch changing) bool { return ch.at <= it.at })
	if len(by) == 0 && it.due == nil {
		return false
	}
	if it.change == nil {
		it.change = it.trigger()
	}
	it.setTrigger(it.change, by, it.due, left)
	return true
}

// starts reports whether the change of an item makes what is not on the host.
func (it *item) starts() bool { return it.change != nil && !it.exists }

// dueLater reports whether what is due to the item waits until every resource is
// done: a source of it is still to change after the item's turn, and that can put
// right what made the action fail. It does not wait when a source that the config
// lists asks for the action as well. The config says that this comes at the turn,
// and what depends on the item may need it.
func (it *item) dueLater(changed changes) bool {
	if it.due == nil {
		return false
	}
	listed := func(src string) bool { return holdsAny(it.res.TriggeredBy, graph.Names(src)) }
	if len(it.heard(changed, func(ch changing) bool { return ch.at <= it.at && listed(ch.addr) })) > 0 {
		return false
	}
	waits := false
	for src := range it.due.By {
		if listed(src) {
			return false
		}
		waits = waits || slices.ContainsFunc(changed[src], func(ch changing) bool { return ch.addr == src && ch.late(it) })
	}
	return waits
}

// firesLate reports whether the item's trigger action runs once every resource is
// done, for what the turns of the items hold.
func (it *item) firesLate(changed changes) bool {
	return it.typ.Triggerable() && (it.waits && !it.starts() || len(it.heard(changed, func(ch changing) bool { return ch.late(it) })) > 0)
}

// fireLate sets the item's late change, for what changed after its turn, what waited
// and what the actions in ran trigger, and reports whether there is any.
func (it *item) fireLate(changed, ran changes, left func(addr string) bool) bool {
	var due *state.Due
	waited := it.waits && !it.starts()
	if waited {
		due = it.due
	}
	by := it.heard(changed, func(ch changing) bool { return ch.late(it) || waited && ch.at <= it.at })
	for _, src := range it.heard(ran, func(changing) bool { return true }) {
		if !slices.Contains(by, src) {
			by = append(by, src)
		}
	}
	if len(by) == 0 && due == nil {
		return false
	}
	it.late = it.trigger()
	it.setTrigger(it.late, by, due, left)
	return true
}

// setTrigger makes ch run the trigger action that by and what is due fire. Of
// several, it is the strongest.
func (it *item) setTrigger(ch *Change, by []string, due *state.Due, left func(addr string) bool) {
	if due != nil {
		ch.Due = map[string]time.Time{}
		for _, src := range slices.Sorted(maps.Keys(due.By)) {
			if ch.Due[src] = due.By[src].Since; !slices.Contains(by, src) {
				by = append(by, src)
			}
		}
	}
	var actions []string
	for _, src := range by {
		actions = append(actions, it.firedBy(src, left(src), it.due))
	}
	ch.TriggeredBy, ch.TriggerAction = by, it.typ.StrongestAction(actions...)
}

// lateOrder returns the items whose trigger action can run once every resource is
// done, in the order in which it does: those that first holds for, and what their
// actions trigger in turn. Each comes after those that it lists, and also after
// those that it listed until now, unless they depend on it by now.
func lateOrder(g *graph.Graph, items []*item, first func(*item) bool) ([]*item, error) {
	late := map[*item]bool{}
	var add func(it *item)
	add = func(it *item) {
		if late[it] {
			return
		}
		late[it] = true
		names := graph.Names(it.res.Address())
		for _, other := range items {
			if other.lists(names) {
				add(other)
			}
		}
	}
	for _, it := range items {
		if first(it) {
			add(it)
		}
	}
	byAddr := map[string]*item{}
	var pairs [][2]int
	for i, it := range items {
		byAddr[it.res.Address()] = it
		for j := i + 1; late[it] && j < len(items); j++ {
			if late[items[j]] && it.lists(graph.Names(items[j].res.Address())) {
				pairs = append(pairs, [2]int{i, j})
			}
		}
	}
	after := map[string][]string{}
	if putBehind(g, items, pairs, after) {
		var err error
		if items, err = reorder(g, byAddr, after); err != nil {
			return nil, err
		}
	}
	return slices.DeleteFunc(slices.Clone(items), func(it *item) bool { return !late[it] }), nil
}

// trigger is the change of an item that only runs its trigger action.
func (it *item) trigger() *Change {
	return &Change{Address: it.res.Address(), Type: it.res.Type, ID: it.id, Action: Trigger}
}

// firedBy returns the action that a change to the resource at src fires, one of
// those that triggers the item: what the config says of src, by any of its
// graph.Names, or what it said when the action became due, or at the last apply.
// The config goes first, but for a src that left it, which fires what it did
// before. When none names an action, as in a record from before the type had
// several, any could be meant.
func (it *item) firedBy(src string, left bool, due *state.Due) string {
	names := graph.Names(src)
	said := []map[string]string{it.res.TriggerActions}
	before := []map[string]string{}
	if due != nil {
		if owed, ok := due.By[src]; ok {
			before = append(before, map[string]string{src: owed.Action})
		}
	}
	before = append(before, it.listedActions)
	if left {
		said = append(before, said...)
	} else {
		said = append(said, before...)
	}
	for _, actions := range said {
		var fired []string
		for _, n := range names {
			if a, ok := actions[n]; ok {
				fired = append(fired, a)
			}
		}
		if len(fired) > 0 {
			return it.typ.StrongestAction(fired...)
		}
	}
	return it.typ.StrongestAction("")
}

// checkTriggerActions reports a resource of a graph that does not say, or says
// wrongly, which of the type's trigger actions its triggers fire.
func checkTriggerActions(t *resource.Type, r graph.Resource) error {
	if len(t.TriggerActions()) > 0 {
		for _, src := range r.TriggeredBy {
			if a := r.TriggerActions[src]; !t.HasTriggerAction(a) {
				return fmt.Errorf("triggered by %s with the action %q, which %s does not have", src, a, t.Name)
			}
		}
	}
	for src := range r.TriggerActions {
		if len(t.TriggerActions()) == 0 || !slices.Contains(r.TriggeredBy, src) {
			return fmt.Errorf("has a trigger action for %s, which does not fire one", src)
		}
	}
	return nil
}

// checkRemovals has each type check the deletes pl plans of it
// (resource.RemovalChecker), all together and in the order they run: a
// refusal becomes a problem, and what a delete takes along goes on the
// change that announces it. The record of an item whose match is a problem,
// or taken over by an import first, is not checked: the host is not yet as
// its removal finds it.
func (e *Engine) checkRemovals(c *resource.Ctx, pl *planned) error {
	matched, place := map[*state.Record]bool{}, map[string]int{}
	for i, it := range pl.items {
		matched[it.rec] = it.unmarked
		place[it.res.Address()] = i
	}
	c.RemovedLast = map[string]bool{}
	// Without items, the first step is the last one too: nothing is applied
	// before it.
	for step, recs := range pl.steps {
		for _, rec := range recs {
			if i, replaced := place[rec.Address]; replaced && step > i || step > 0 && step >= len(pl.items) {
				c.RemovedLast[rec.Type+" "+rec.ID] = true
			}
		}
	}
	byType := map[string][]*state.Record{}
	for _, rec := range slices.Concat(pl.steps...) {
		if pl.actions[recKey(rec)] == Delete && !matched[rec] {
			byType[rec.Type] = append(byType[rec.Type], rec)
		}
	}
	for _, name := range slices.Sorted(maps.Keys(byType)) {
		t, ok := e.Registry[name]
		if !ok {
			continue
		}
		checks, err := t.CheckRemovals(c, byType[name])
		if err != nil {
			return err
		}
		for i, check := range checks {
			rec := byType[name][i]
			inConfig := slices.ContainsFunc(pl.items, func(it *item) bool { return it.res.Address() == rec.Address })
			if check.Problem == "" && check.Loses != "" && !pl.decided(rec) {
				check.Problem = check.Loses + ", which deleting it loses for good. Say what happens to it with\n" + onRemoveBlock(rec, inConfig, decision)
			}
			if msg := check.Problem; msg != "" {
				if check.OrForget {
					msg += fmt.Sprintf("\nTo leave %s on the host instead, set\n%s", rec.ID, onRemoveBlock(rec, inConfig, `"forget"`))
				}
				pl.plan.Problems = append(pl.plan.Problems, Problem{Address: rec.Address, Message: msg})
			}
			for j := range pl.plan.Changes {
				ch := &pl.plan.Changes[j]
				if ch.Address == rec.Address && (ch.Action == Delete && ch.ID == rec.ID || ch.Action == Replace && ch.OldID == rec.ID) {
					ch.Takes = check.Takes
				}
			}
		}
	}
	return nil
}

// setImports gives each item the import that covers it: the config's, or one
// `tend import` left in the state.
func setImports(g *graph.Graph, st *state.State, items []*item) error {
	ids := maps.Clone(st.Imports)
	if ids == nil {
		ids = map[string]string{}
	}
	for _, i := range g.Imports {
		ids[i.To] = i.ID
	}
	for _, it := range items {
		id, ok := ids[it.res.Address()]
		if !ok {
			continue
		}
		it.imp = &resource.Import{ID: id}
		if err := it.typ.CheckImport(*it.imp); err != nil {
			return fmt.Errorf("%s: %w", it.res.Address(), err)
		}
	}
	return nil
}

// match looks for what a resource.Matcher type's item looks like on the
// host, when nothing there carries its ID: as its record has it, which is
// what tend made when someone took the ID away by hand, then as the config
// has it. An import takes it over, so the item goes on as if it existed;
// without one it is a problem: tend cannot know whether it is the same
// thing, and creating another would do twice what the config says once.
func match(c *resource.Ctx, it *item, p *Plan) error {
	if !it.typ.NeedsImport() {
		return nil
	}
	recorded, imp := lostSpec(c, it), it.imp
	if recorded != nil && imp == nil && len(it.rec.Lifecycle.IgnoreChanges) > 0 {
		// What was ignored may not be as recorded: look as an import does.
		imp = &resource.Import{}
	}
	for _, try := range []struct {
		spec any
		imp  *resource.Import
	}{{recorded, imp}, {it.spec, it.imp}} {
		if try.spec == nil {
			continue
		}
		live, err := it.typ.Match(c, try.spec, try.imp)
		if err != nil {
			return err
		}
		if live == nil {
			continue
		}
		it.unmarked = true
		if it.imp != nil {
			it.live, it.exists, it.claim = live, true, try.spec
			return nil
		}
		addr := it.res.Address()
		p.Problems = append(p.Problems, Problem{Address: addr, Message: fmt.Sprintf(
			`the host already has one like it that tend does not manage. To take it over, add
  import {
    to = %s
  }
or run tend import %s. Otherwise delete it from the host.`, addr, shellQuote(addr))})
		return nil
	}
	return nil
}

// lostSpec is the spec it was last applied with, when the host has nothing
// with the ID that gave it, or nil. An item whose ID the config changed is
// new, but what it replaces is there as long as no one took its ID away.
func lostSpec(c *resource.Ctx, it *item) any {
	if it.rec == nil {
		return nil
	}
	spec, err := it.typ.Decode(it.rec.Spec)
	if err != nil {
		return nil
	}
	if it.rec.ID != it.id {
		if _, there, err := it.typ.Read(c, spec); err == nil && there {
			return nil
		}
	}
	return spec
}

// decision is what on_remove can be, for a config that must say it.
const decision = `"delete"   # or "forget", which leaves it on the host`

// undecided says how to decide about rec, a resource tend adopted, which
// the config replaces (inConfig) or no longer has.
func undecided(rec *state.Record, inConfig bool) string {
	was := fmt.Sprintf("%s was on the host before tend managed it, so tend does not delete it unasked. ", rec.ID)
	block := onRemoveBlock(rec, inConfig, decision)
	if inConfig {
		return was + "The config now manages another one instead: say what happens to the old one with\n" + block
	}
	return was + "Say what happens to it with\n" + block
}

// onRemoveBlock is the config that sets on_remove for rec, whose address is
// still in the config (inConfig), as when it is replaced, or no longer.
func onRemoveBlock(rec *state.Record, inConfig bool, onRemove string) string {
	if inConfig {
		return fmt.Sprintf(`  lifecycle {
    on_remove = %s
  }
in the resource.`, onRemove)
	}
	return fmt.Sprintf(`  removed {
    from      = %s
    on_remove = %s
  }`, rec.Address, onRemove)
}

// shellQuote quotes an address for a shell when it has a for_each key.
func shellQuote(addr string) string {
	if strings.ContainsAny(addr, "[\"") {
		return "'" + strings.ReplaceAll(addr, "'", `'\''`) + "'"
	}
	return addr
}

// isSetting reports whether rec, by the spec it was last applied with, is a
// value the host always has.
func (e *Engine) isSetting(c *resource.Ctx, rec *state.Record) bool {
	t, ok := e.Registry[rec.Type]
	if !ok {
		return false
	}
	spec, err := t.Decode(rec.Spec)
	return err == nil && t.IsSetting(c, spec)
}

// leavesValue reports whether removing rec leaves a value that the host always
// has: rec is a setting, and tend made nothing that its removal deletes
// (resource.Deleter).
func (e *Engine) leavesValue(c *resource.Ctx, rec *state.Record) (bool, error) {
	if !e.isSetting(c, rec) {
		return false, nil
	}
	deletes, err := e.Registry[rec.Type].Deletes(c, rec)
	if err != nil {
		return false, fmt.Errorf("%s: what removing it deletes: %w", rec.Address, err)
	}
	return !deletes, nil
}

// wasAbsent reports whether rec, by the spec it was last applied with, kept
// what is at its paths off the host.
func (e *Engine) wasAbsent(rec *state.Record) bool {
	t, ok := e.Registry[rec.Type]
	if !ok {
		return false
	}
	spec, err := t.Decode(rec.Spec)
	return err == nil && t.IsAbsent(spec)
}

// checkNeeds fails when a resource needs an object (resource.Needer) that
// another resource in the config manages, and no reference or depends_on,
// direct or not, orders that resource first. ids maps "<type> <id>" to the
// address that manages it.
func checkNeeds(items []*item, ids map[string]string) error {
	byName := map[string][]graph.Resource{}
	for _, it := range items {
		for _, n := range graph.Names(it.res.Address()) {
			byName[n] = append(byName[n], it.res)
		}
	}
	for _, it := range items {
		for _, n := range it.typ.Needs(it.spec) {
			addr, ok := ids[n.Type+" "+n.ID]
			if ok && addr != it.res.Address() && !dependsOn(byName, it.res, addr) {
				return fmt.Errorf("%s must come after %s, %s: refer to it or list it in depends_on", it.res.Address(), addr, n.What)
			}
		}
	}
	return nil
}

// dependsOn reports whether r comes after addr: it depends on addr or is
// triggered by it, directly or through other resources. byName holds the
// resources by each of their graph.Names.
func dependsOn(byName map[string][]graph.Resource, r graph.Resource, addr string) bool {
	names := graph.Names(addr)
	seen := map[string]bool{}
	var visit func(r graph.Resource) bool
	visit = func(r graph.Resource) bool {
		for _, d := range deps(r) {
			if slices.Contains(names, d) {
				return true
			}
			if !seen[d] {
				seen[d] = true
				if slices.ContainsFunc(byName[d], visit) {
					return true
				}
			}
		}
		return false
	}
	return visit(r)
}

// allRecords returns the current records, by address, then the deposed ones.
func allRecords(st *state.State) []*state.Record {
	var out []*state.Record
	for _, addr := range slices.Sorted(maps.Keys(st.Resources)) {
		out = append(out, st.Resources[addr])
	}
	return append(out, st.Deposed...)
}

// stillForgotten returns the state's forgotten records but for those that are
// managed again: a resource in the config or a current record is of the same
// thing, or a record made since has the path.
func (e *Engine) stillForgotten(items []*item, st *state.State, names pathNames) []*state.Record {
	if len(st.Forgotten) == 0 {
		return nil
	}
	managed := map[string]bool{} // by type and realID
	serials := map[string]int{}  // of the last record at each claimed path, as resolved
	for _, it := range items {
		managed[it.res.Type+" "+realID(it.typ, it.spec, it.id)] = true
	}
	for _, rec := range allRecords(st) {
		real := names.records[rec]
		managed[rec.Type+" "+real] = true
		if t, ok := e.Registry[rec.Type]; ok && t.ClaimsPath {
			serials[real] = max(serials[real], rec.Serial)
		}
	}
	return slices.DeleteFunc(slices.Clone(st.Forgotten), func(rec *state.Record) bool {
		t, ok := e.Registry[rec.Type]
		real := names.records[rec]
		return !ok || managed[rec.Type+" "+real] || t.ClaimsPath && serials[real] > rec.Serial
	})
}

// takeOver gives each item the record it goes on with or the prior it
// removes before it is created, and returns those records: they are
// neither orphans nor replaced.
//
// A record goes on with the item that has its identity (type and ID): the
// item at its address, or, when that item has another identity now or left
// the config, the item that has it, such as a renamed block or a path one
// resource leaves and another takes. The record moves to that item, and the
// host is untouched; deposed records are taken the same way. A path whose
// record of another type leaves the config is the prior of the item that
// claims it, removed before that item is created. An item whose own record
// goes to another item starts afresh: it is created, not replaced.
func takeOver(reg resource.Registry, items []*item, st *state.State) map[*state.Record]bool {
	taken := map[*state.Record]bool{}
	for _, it := range items {
		if it.continues() {
			taken[it.rec] = true
		}
	}
	// Records whose identity leaves its address, by type and ID and, for
	// path types, by path, as resolved.
	leaving := map[string]*state.Record{}
	paths := map[string]*state.Record{}
	for _, rec := range allRecords(st) {
		if taken[rec] {
			continue
		}
		if key := rec.Type + " " + rec.ID; leaving[key] == nil {
			leaving[key] = rec
		}
		if t, ok := reg[rec.Type]; ok && t.ClaimsPath {
			if real := recordRealID(t, rec); paths[real] == nil {
				paths[real] = rec
			}
		}
	}
	release := func() {
		for _, it := range items {
			if it.rec != nil && !it.continues() && taken[it.rec] {
				it.rec = nil
			}
		}
	}
	for _, it := range items {
		if it.continues() {
			continue
		}
		if rec := leaving[it.res.Type+" "+it.id]; rec != nil && !taken[rec] {
			taken[rec] = true
			it.rec = rec
			if rec.Address != it.res.Address() {
				it.movedFrom = rec.Address
			}
		}
	}
	release()
	for _, it := range items {
		if !it.typ.ClaimsPath || it.continues() || (it.rec != nil && it.typ.DeletesBeforeReplace()) {
			continue
		}
		// One of the item's own type is there only by a link the apply
		// changes (sameByAnotherPath): it is no prior of what will be there.
		if rec := paths[resource.RealEntry(it.id)]; rec != nil && !taken[rec] && rec.Type != it.res.Type {
			taken[rec] = true
			it.prior = rec
		}
	}
	release()
	// An apply that stopped before it reached a replacement left the old
	// record deposed: it still goes before the item is created.
	for _, it := range items {
		if it.rec != nil || !it.typ.DeletesBeforeReplace() {
			continue
		}
		for _, rec := range st.Deposed {
			if !taken[rec] && rec.Address == it.res.Address() {
				it.rec = rec
			}
		}
	}
	return taken
}

// unread says of a resource that Read could not look for it (resource.Ctx.Unseen),
// and why.
func unread(unmet resource.Unmet) string {
	if unmet.Now == "" {
		return "could not be read"
	}
	return "could not be read: " + unmet.Now
}

// readSince returns what to compare for drift: the observation recorded at
// the last apply and the resource as it is now, and whether it exists now, or
// that Read could not look (resource.Ctx.Unseen) and what a message says instead
// (resource.Unmet).
// Both are read under the spec of the last apply, so a spec that starts or
// stops observing an attribute changes nothing on the host, and both are
// shown as the config lets a plan show them now (resource.Concealer), so a
// value it hides never appears. The new spec's reading is used when the stored
// spec does not decode, equals the new spec once normalized, or cannot be
// read; and its values, when the resource is absent under the stored spec.
// Drift is a report: an obsolete spec must never fail a plan.
//
// A resource whose path holds a path in kept, which the last apply managed
// and no resource in the config of that type does now, is read again with
// those paths managed, as the last apply read it: a file whose record is forgotten is
// the update of a purging directory or of a repository that owns what is in
// it, not a change outside tend. So is a resource.Surveyor's when a record
// leaves the config.
func readSince(c *resource.Ctx, it *item, kept map[string]bool, declared map[string]any) (was, now map[string]any, exists, unseen bool, unmet resource.Unmet) {
	spec, specChanged := it.spec, false
	if !bytes.Equal(it.rec.Spec, it.stored) {
		// Both as the state keeps them: one can have a digest where the
		// config has a value.
		old, err := it.typ.Decode(it.rec.Spec)
		stored, serr := it.typ.Decode(it.stored)
		if err == nil && serr == nil && !reflect.DeepEqual(old, stored) {
			spec, specChanged = old, true
		}
	}
	was, now, exists = it.typ.Conceal(c, spec, it.spec, it.rec.Observed), it.typ.Conceal(c, it.spec, it.spec, it.live), it.exists
	unseen, unmet = it.unseen, it.unmet
	view := lastView(c, it, kept, declared)
	if !specChanged && view == c {
		return
	}
	done := it.surveying(view)
	live, ok, err := it.typ.Read(view, spec)
	done()
	if err != nil {
		return
	}
	if !ok {
		return was, now, false, view.Unseen, view.Unmet
	}
	return was, it.typ.Conceal(c, spec, it.spec, live), true, false, unmet
}

// lastView is c with the paths in kept under the item's managed again and the
// resources in declared, as the last apply had them, or c itself when that is
// nothing to the item: kept holds none under its path, and it is no
// resource.Surveyor's or no resource left. Nothing leaves the config in that view.
func lastView(c *resource.Ctx, it *item, kept map[string]bool, declared map[string]any) *resource.Ctx {
	var under []string
	for p := range kept {
		if strings.HasPrefix(p, it.id+"/") {
			under = append(under, p)
		}
	}
	if len(under) == 0 && (!it.typ.Surveys() || len(declared)+len(c.Forgotten) == 0) {
		return c
	}
	v := *c
	v.Forgotten, v.Removing = nil, nil
	v.Managed, v.Leaving, v.Absent, v.Declared = maps.Clone(c.Managed), map[string]bool{}, maps.Clone(c.Absent), maps.Clone(c.Declared)
	maps.Copy(v.Declared, declared)
	for _, p := range under {
		v.Managed[p] = true
		delete(v.Absent, p)
	}
	return &v
}

// reorder returns the items in dependency order, with each also after the
// addresses that after holds for its own. It fails when that is a cycle.
func reorder(g *graph.Graph, byAddr map[string]*item, after map[string][]string) ([]*item, error) {
	rs := slices.Clone(g.Resources)
	for i, r := range rs {
		rs[i].DependsOn = slices.Concat(r.DependsOn, after[r.Address()])
	}
	ordered, err := (&graph.Graph{Resources: rs}).Order()
	if err != nil {
		return nil, err
	}
	items := make([]*item, 0, len(ordered))
	for _, r := range ordered {
		items = append(items, byAddr[r.Address()])
	}
	return items, nil
}

// putBehind adds to after, for each pair of items, that the first comes after
// the second, but for a second one that depends on the first. It reports whether
// it added any. The pairs are sorted.
func putBehind(g *graph.Graph, items []*item, pairs [][2]int, after map[string][]string) bool {
	if len(pairs) == 0 {
		return false
	}
	users := map[string][]string{} // the addresses that depend on each name
	for _, r := range g.Resources {
		addr := r.Address()
		for _, d := range slices.Concat(deps(r), after[addr]) {
			users[d] = append(users[d], addr)
		}
	}
	// held has the names of the first item and of all that depends on it. What
	// this comes after changes nothing there, so it holds for all its pairs.
	var held map[string]bool
	var hold func(addr string)
	hold = func(addr string) {
		for _, n := range graph.Names(addr) {
			if !held[n] {
				held[n] = true
				for _, user := range users[n] {
					hold(user)
				}
			}
		}
	}
	added := false
	for i, pair := range pairs {
		first, second := items[pair[0]].res.Address(), items[pair[1]].res.Address()
		if i == 0 || pair[0] != pairs[i-1][0] {
			held = map[string]bool{}
			hold(first)
		}
		if !held[second] {
			after[first], users[second] = append(after[first], second), append(users[second], first)
			added = true
		}
	}
	return added
}

// waitsForRepair returns a function that gives the step from which a record
// finds what it depends on, directly or not, on the host as the last apply
// left it: 0, or the one after the items that put back what was deleted or
// changed by hand.
func waitsForRepair(items []*item, st *state.State) func(rec *state.Record) int {
	repaired := map[*state.Record]int{}
	for i, it := range items {
		if it.repairs {
			repaired[it.rec] = i + 1
		}
	}
	byName := map[string][]*state.Record{} // by each of their graph.Names
	for addr, rec := range st.Resources {
		for _, n := range graph.Names(addr) {
			byName[n] = append(byName[n], rec)
		}
	}
	steps := map[string]int{}
	var step func(rec *state.Record) int
	step = func(rec *state.Record) int {
		n := 0
		for _, d := range rec.DependsOn {
			if _, ok := steps[d]; !ok {
				steps[d] = 0 // a cycle ends here
				for _, dep := range byName[d] {
					steps[d] = max(steps[d], repaired[dep], step(dep))
				}
			}
			n = max(n, steps[d])
		}
		return n
	}
	return step
}

// recKey identifies a record among current and deposed ones.
func recKey(r *state.Record) string { return r.Address + " " + r.ID }

// removal says when a record leaves the host, in steps: step i comes right
// before item i, the last one after all items.
type removal struct {
	at   int // when it goes if nothing else matters
	from int // it must not go sooner
	by   int // it must not go later; this wins over from
	// triggers are the items whose trigger action should not find it, in
	// order. It goes before the first of them for which it is ready.
	triggers []int
	// ready is the first step to which triggers can bring it forward, unless it
	// goes sooner without them: the one after its replacement is made. It is
	// past the last step for a record that the actions may have to let go of
	// first.
	ready int
	// clears: it goes at the end of step at, to make way for that item.
	clears bool
}

// deleteOrder orders the records that leave the host, those of leave, and
// returns them by step, up to step last. Each record comes before the
// records it depends on, and before the records of the directories that
// hold its paths: dependents, and what is inside a directory, are removed
// first. A directory's removal deletes everything in it, and nothing in it
// is left to remove then; creating it needed no depends_on when it existed
// already. Otherwise records go in reverse of the order tend created or
// adopted them, which undoes what no depends_on can order, such as
// instances of one for_each.
//
// The order holds across the steps, and moves records from the step they
// ask for:
//
//   - A record goes no later than one that must wait for it, such as the old
//     path of a file that moves out of a directory leaving the config, or
//     out of one a symlink takes the place of. It is removed before its
//     replacement exists, but waiting would keep nothing: the directory's
//     removal deletes it, and past that its path can lead through the
//     symlink to another file.
//   - A record goes no sooner than those it must wait for: what a
//     resource.DeleteLast record depends on, removed first, would take that
//     along before the items let go of it, and what a record depends on that
//     waits for its tool to come back would be gone when it does.
//
// A record that must go by a step, such as one that leaves the config and that
// a trigger lists, takes the records it waits for with it, whatever those wait
// for. One that only should go before an item (removal.triggers) does so once
// all of them are ready, or gone. An item that comes too soon for that is in
// early, once with each item that it would have to come after.
func deleteOrder(c *resource.Ctx, leave map[*state.Record]removal, last int, types resource.Registry) (steps [][]*state.Record, early [][2]int) {
	recs := slices.SortedFunc(maps.Keys(leave), func(a, b *state.Record) int {
		if a.Serial != b.Serial {
			return b.Serial - a.Serial
		}
		return strings.Compare(recKey(a), recKey(b))
	})
	// after maps a record to those removed after it.
	before, after := removedBefore(c, recs, types), map[*state.Record][]*state.Record{}
	for _, r := range recs {
		for _, other := range before[r] {
			after[other] = append(after[other], r)
		}
	}
	done := map[*state.Record]bool{}
	var order []*state.Record
	var visit func(r *state.Record)
	visit = func(r *state.Record) {
		if done[r] {
			return
		}
		done[r] = true
		for _, other := range before[r] {
			visit(other)
		}
		order = append(order, r)
	}
	for _, r := range recs {
		visit(r)
	}

	// by is the last step each record can go at: its own, or that of a
	// record that waits for it. at is where it goes: as asked, within from and
	// by.
	by, at := map[*state.Record]int{}, map[*state.Record]int{}
	for _, r := range recs {
		by[r] = leave[r].by
	}
	// clears says that a record goes right before its item, at the end of
	// the step: nothing removed after it has to go sooner.
	clears := func(r *state.Record) bool {
		return leave[r].clears && by[r] == leave[r].at &&
			!slices.ContainsFunc(after[r], func(other *state.Record) bool { return by[other] == by[r] })
	}
	place := func() {
		for _, r := range slices.Backward(order) {
			for _, other := range before[r] {
				by[other] = min(by[other], by[r])
			}
		}
		// from is the first step each can go at: its own, or that of a record it
		// waits for, or the one after, when that goes right before its item.
		from := map[*state.Record]int{}
		for _, r := range order {
			from[r] = min(max(from[r], leave[r].from), by[r])
			at[r] = min(max(leave[r].at, from[r]), by[r])
			next := from[r]
			if clears(r) {
				next = by[r] + 1
			}
			for _, other := range after[r] {
				from[other] = max(from[other], next)
			}
		}
		for _, r := range slices.Backward(order) {
			for _, other := range before[r] {
				at[other] = min(at[other], at[r])
			}
		}
	}
	place()

	// ready is the first step to which triggers can bring each record forward:
	// its own, or the one where it goes without them. behind is the item that a
	// trigger's must come after for that: the one before the step, or the one that
	// the record makes way for. all is ready for the record and those that go
	// before it.
	ready, behind, all := map[*state.Record]int{}, map[*state.Record]int{}, map[*state.Record]int{}
	for _, r := range order {
		ready[r], behind[r] = leave[r].ready, leave[r].ready-1
		if at[r] < min(ready[r], last) {
			ready[r], behind[r] = at[r], at[r]
		}
		all[r] = ready[r]
		for _, other := range before[r] {
			all[r] = max(all[r], all[other])
		}
	}
	tooSoon := map[int][]*state.Record{} // the records that each trigger's item comes too soon for
	for _, r := range recs {
		for _, i := range leave[r].triggers {
			if i >= all[r] {
				by[r] = min(by[r], i)
				break
			}
			if all[r] <= last {
				tooSoon[i] = append(tooSoon[i], r)
			}
		}
	}
	for i, waiting := range tooSoon {
		seen := map[*state.Record]bool{}
		var visit func(r *state.Record)
		visit = func(r *state.Record) {
			if seen[r] || all[r] <= i {
				return
			}
			seen[r] = true
			if ready[r] > i && behind[r] < last { // past that in a cycle alone
				early = append(early, [2]int{i, behind[r]})
			}
			for _, other := range before[r] {
				visit(other)
			}
		}
		for _, r := range waiting {
			visit(r)
		}
	}
	place()

	steps = make([][]*state.Record, last+1)
	clearing := make([][]*state.Record, last+1)
	for _, r := range order {
		if clears(r) {
			clearing[at[r]] = append(clearing[at[r]], r)
		} else {
			steps[at[r]] = append(steps[at[r]], r)
		}
	}
	for i := range steps {
		steps[i] = append(steps[i], clearing[i]...)
	}
	return steps, early
}

// removedBefore maps each of recs, records that leave the host, to those of them
// that must be removed before it: the ones that depend on it, and the ones with
// a path in the directory that is its own.
func removedBefore(c *resource.Ctx, recs []*state.Record, types resource.Registry) map[*state.Record][]*state.Record {
	before := map[*state.Record][]*state.Record{}
	byName := map[string][]*state.Record{} // by each of their graph.Names
	atPath := map[string][]*state.Record{}
	for _, r := range recs {
		for _, n := range graph.Names(r.Address) {
			byName[n] = append(byName[n], r)
		}
		if t, ok := types[r.Type]; ok && t.ClaimsPath {
			atPath[r.ID] = append(atPath[r.ID], r)
		}
	}
	for _, r := range recs {
		for _, d := range r.DependsOn {
			for _, dep := range byName[d] {
				before[dep] = append(before[dep], r)
			}
		}
		for _, p := range recordPaths(c, types[r.Type], r) {
			for p != filepath.Dir(p) {
				p = filepath.Dir(p)
				for _, dir := range atPath[p] {
					before[dir] = append(before[dir], r)
				}
			}
		}
	}
	return before
}

// recordPaths is the host paths a record manages: its ID for a type that
// claims its path, and the paths a PathKeeper keeps under the spec it was
// last applied with. A spec that no longer decodes, or whose paths cannot
// be known, adds none.
func recordPaths(c *resource.Ctx, t *resource.Type, r *state.Record) []string {
	if t == nil {
		return nil
	}
	var paths []string
	if t.ClaimsPath {
		paths = append(paths, r.ID)
	}
	if spec, err := t.Decode(r.Spec); err == nil {
		kept, _ := t.ManagedPaths(c, spec)
		paths = append(paths, kept...)
	}
	return paths
}

// madePaths is recordPaths, but with the place the record says the resource was
// made at (resource.Placed) instead of its ID, which can lead elsewhere now.
func madePaths(c *resource.Ctx, t *resource.Type, r *state.Record) []string {
	paths, at := recordPaths(c, t, r), t.MadeAt(r.Data)
	if at == "" {
		return paths
	}
	return append(slices.DeleteFunc(paths, func(p string) bool { return p == r.ID }), at)
}

// ignores reports whether attr keeps what was done to it by hand: the lifecycle
// ignores it, and the config did not change it since the last apply. It did when
// the desired value is not the one recorded then (both absent included), but for
// a value from outside the config (resource.Follower): that can become another one
// by itself, so there the settings count that say what to follow. A record whose
// spec no longer decodes does not tell those.
func (it *item) ignores(attr string) bool {
	if !it.res.Lifecycle.Ignores(attr) {
		return false
	}
	if now, ok := it.typ.Followed(attr, it.spec); ok {
		if old, err := it.typ.Decode(it.rec.Spec); err == nil {
			was, _ := it.typ.Followed(attr, old)
			return reflect.DeepEqual(was, now)
		}
	}
	return reflect.DeepEqual(it.desired[attr], it.rec.Observed[attr])
}

// settle sets it.settled to the observed attributes that the item ignores, with
// their desired values: an update must not change them, though they may differ,
// while it converges the others. One that Desired leaves out is nil, whether the
// host has it or not: it can come to have it before the update, as a file made by
// an earlier resource of the run is unmanaged in a directory that had none.
func (it *item) settle() {
	it.settled = map[string]any{}
	for _, attr := range it.typ.ObservedAttributes() {
		if it.ignores(attr) {
			it.settled[attr] = it.desired[attr]
		}
	}
}

// keepIgnored puts back in observed the recorded value of each attribute in
// settled, which keeps what was done to it by hand, and leaves out one the record
// has none of, so the next plan ignores it too.
func keepIgnored(settled, observed, recorded map[string]any) {
	for attr := range settled {
		if v, ok := recorded[attr]; ok {
			observed[attr] = v
		} else {
			delete(observed, attr)
		}
	}
}

// diff lists attributes whose values differ between from and to, skipping
// those skip reports true for.
func diff(from, to map[string]any, skip func(string) bool) []FieldDiff {
	keys := map[string]bool{}
	for k := range from {
		keys[k] = true
	}
	for k := range to {
		keys[k] = true
	}
	names := make([]string, 0, len(keys))
	for k := range keys {
		names = append(names, k)
	}
	sort.Strings(names)
	var out []FieldDiff
	for _, k := range names {
		if skip != nil && skip(k) {
			continue
		}
		if !reflect.DeepEqual(from[k], to[k]) {
			out = append(out, FieldDiff{Attr: k, Old: from[k], New: to[k]})
		}
	}
	return out
}

// samePlan reports whether two plans describe the same changes.
func samePlan(a, b *Plan) bool {
	text := func(p Plan) string {
		p.Notes = nil
		p.Drift = slices.Clone(p.Drift)
		for i := range p.Drift {
			p.Drift[i].Printed = ""
		}
		raw, _ := json.Marshal(p)
		return string(raw)
	}
	return text(*a) == text(*b)
}
