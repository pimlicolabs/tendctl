// Package engine plans and applies a graph on the host it runs on.
package engine

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"sort"

	"github.com/pimlicolabs/tendctl/pkg/graph"
	"github.com/pimlicolabs/tendctl/pkg/resource"
	"github.com/pimlicolabs/tendctl/pkg/state"
)

// Action is what a plan does to one resource.
type Action string

const (
	Create  Action = "create"  // make it exist (or adopt it, when Adopt is set)
	Update  Action = "update"  // converge it to its spec
	Replace Action = "replace" // its identity changed: create the new one, delete the old (old first for resource.DeleteBeforeReplace types)
	Delete  Action = "delete"  // removed from config: undo it
	Forget  Action = "forget"  // removed from config with on_remove = "forget"
	Trigger Action = "trigger" // only its trigger action runs, because a trigger changed
	Move    Action = "move"    // renamed in the config: the record moves, the host is untouched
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
	ID      string `json:"id"`
	Action  Action `json:"action"`
	// Adopt is set on a create when the resource already exists on the host.
	Adopt bool `json:"adopt,omitempty"`
	// OldID is the identity being replaced.
	OldID string `json:"old_id,omitempty"`
	// MovedFrom is the resource's previous address, when it was renamed in
	// the config.
	MovedFrom string      `json:"moved_from,omitempty"`
	Diff      []FieldDiff `json:"diff,omitempty"`
	// TriggeredBy lists the changing resources that fire this resource's
	// trigger action.
	TriggeredBy []string `json:"triggered_by,omitempty"`
	// TextDiff is a unified diff of the content a create, update or
	// replace writes, such as a file's text.
	TextDiff string `json:"text_diff,omitempty"`
	// Sensitive is set when the content changes but must not be shown.
	Sensitive bool `json:"sensitive,omitempty"`
}

// Drift is a managed resource that was changed outside tend since the last
// apply.
type Drift struct {
	Address string `json:"address"`
	ID      string `json:"id"`
	// Gone is set when the resource no longer exists.
	Gone bool        `json:"gone,omitempty"`
	Diff []FieldDiff `json:"diff,omitempty"`
}

// Plan is what an apply would do.
type Plan struct {
	Drift   []Drift  `json:"drift"`
	Changes []Change `json:"changes"`
}

// Empty reports whether the plan changes nothing.
func (p *Plan) Empty() bool { return len(p.Changes) == 0 }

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
	id      string
	live    map[string]any
	exists  bool
	desired map[string]any
	rec     *state.Record
	change  *Change
	// recreate: managed, but absent under the new spec, because it was
	// deleted by hand (a Create) or the spec changed (an Update). Create
	// makes it exist, and the record keeps its undo data and ownership.
	recreate bool
	// movedFrom is the address of a record this resource takes over: same
	// type and identity, renamed in the config.
	movedFrom string
	// deleteFirst are records removed before this resource is created: the
	// item's own old record, when its type deletes before it replaces
	// (resource.DeleteBeforeReplace); such a record of another item whose
	// old identity is this one's new one; or a record of another type that
	// manages the same path and leaves the config.
	deleteFirst []*state.Record
}

// planned is a plan plus what apply needs to execute it.
type planned struct {
	plan    *Plan
	items   []*item           // desired resources in dependency order
	orphans []*state.Record   // records that left the config: removed before items
	late    []*state.Record   // replaced and deposed records: removed after items
	actions map[string]Action // delete/forget action per record key
	deleted map[*state.Record]bool
}

func (e *Engine) plan(c *resource.Ctx, g *graph.Graph, st *state.State) (*planned, error) {
	if err := g.Validate(); err != nil {
		return nil, err
	}
	ordered, err := g.Order()
	if err != nil {
		return nil, err
	}

	// Decode everything first: directories that purge need every managed
	// path before they are read.
	items := make([]*item, 0, len(ordered))
	c.Managed, c.Secret = map[string]bool{}, map[string]bool{}
	// ids maps "<type> <id>" to the address that manages it: two resources
	// with one identity would rewrite each other on every apply.
	ids := map[string]string{}
	for _, r := range ordered {
		t, ok := e.Registry[r.Type]
		if !ok {
			return nil, fmt.Errorf("%s: unknown resource type %q", r.Address(), r.Type)
		}
		spec, err := t.Decode(r.Spec)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", r.Address(), err)
		}
		it := &item{res: r, typ: t, spec: spec, id: t.ID(spec), rec: st.Resources[r.Address()]}
		key := r.Type + " " + it.id
		if prev, ok := ids[key]; ok {
			return nil, fmt.Errorf("%s and %s both manage %s %q: keep one", prev, r.Address(), r.Type, it.id)
		}
		ids[key] = r.Address()
		if t.ClaimsPath {
			c.Managed[it.id] = true
		}
		paths, err := t.ManagedPaths(c, spec)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", r.Address(), err)
		}
		for _, p := range paths {
			c.Managed[p] = true
		}
		for _, p := range t.SecretPaths(c, spec) {
			c.Secret[p] = true
		}
		items = append(items, it)
	}

	byAddr := map[string]*item{}
	for _, it := range items {
		byAddr[it.res.Address()] = it
	}
	// A path whose record leaves the config, and whose removal deletes it, is
	// left to that record: orphans are removed first, so a purging directory
	// must not delete it too. A path that removal restores (adopted) or keeps
	// (on_remove = "forget") is not managed: the record runs first, then the
	// purge deletes what it left, in the same apply. Such a path that no
	// resource of the config manages is leaving: a tree that holds it and
	// is deleted can delete it too.
	c.Leaving = map[string]bool{}
	for addr, rec := range st.Resources {
		if t, ok := e.Registry[rec.Type]; ok && t.ClaimsPath && byAddr[addr] == nil &&
			rec.Ownership == state.Owned && rec.Lifecycle.OnRemove != graph.OnRemoveForget {
			if !c.Managed[rec.ID] {
				c.Leaving[rec.ID] = true
			}
			c.Managed[rec.ID] = true
		}
	}
	// What a spec hid when it was last applied is on the host until the
	// next apply, which the plan's diffs show: it stays hidden while its
	// record leaves the config, is replaced, or stops hiding it.
	for _, rec := range append(slices.Collect(maps.Values(st.Resources)), st.Deposed...) {
		t, ok := e.Registry[rec.Type]
		if !ok {
			continue
		}
		if spec, err := t.Decode(rec.Spec); err == nil {
			for _, p := range t.SecretPaths(c, spec) {
				c.Secret[p] = true
			}
		}
	}
	// Records that leave the config, by type and identity and by path: a
	// desired resource that manages the same thing takes them over.
	orphans := map[string]*state.Record{}
	orphanPaths := map[string]*state.Record{}
	for addr, rec := range st.Resources {
		if _, ok := byAddr[addr]; ok {
			continue
		}
		orphans[rec.Type+" "+rec.ID] = rec
		if t, ok := e.Registry[rec.Type]; ok && t.ClaimsPath {
			orphanPaths[rec.ID] = rec
		}
	}
	taken := map[*state.Record]bool{}

	p := &Plan{Drift: []Drift{}, Changes: []Change{}}
	for _, it := range items {
		addr := it.res.Address()
		if rec := orphans[it.res.Type+" "+it.id]; it.rec == nil && rec != nil {
			it.rec, it.movedFrom, taken[rec] = rec, rec.Address, true
		}
		it.live, it.exists, err = it.typ.Read(c, it.spec)
		if err != nil {
			return nil, fmt.Errorf("%s: read: %w", addr, err)
		}
		it.desired, err = it.typ.Desired(c, it.spec)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", addr, err)
		}
		base := Change{Address: addr, Type: it.res.Type, ID: it.id}

		switch {
		case it.rec == nil:
			ch := base
			ch.Action, ch.Adopt = Create, it.exists
			ch.Diff = diff(it.live, it.desired, nil)
			it.change = &ch
		case it.rec.ID != it.id:
			if it.rec.Lifecycle.PreventDestroy {
				return nil, fmt.Errorf("%s: replacing %s needs deleting it, and it has prevent_destroy", addr, it.rec.ID)
			}
			ch := base
			ch.Action, ch.OldID, ch.Adopt = Replace, it.rec.ID, it.exists
			ch.Diff = diff(it.live, it.desired, nil)
			it.change = &ch
			// Old and new identities that can overlap on the host: the old
			// record goes first, so the new resource takes the host as the
			// old one leaves it instead of adopting tend's own change.
			if it.typ.DeletesBeforeReplace() {
				it.deleteFirst, taken[it.rec] = []*state.Record{it.rec}, true
			}
		default:
			lc := it.res.Lifecycle
			was, now, existed := readSince(c, it)
			if !it.exists && !existed {
				p.Drift = append(p.Drift, Drift{Address: addr, ID: it.id, Gone: true})
				ch := base
				ch.Action = Create
				ch.Diff = diff(nil, it.desired, nil)
				it.change, it.recreate = &ch, true
				break
			}
			if d := diff(was, now, lc.Ignores); len(d) > 0 {
				p.Drift = append(p.Drift, Drift{Address: addr, ID: it.id, Diff: d})
			}
			if !it.exists {
				// It exists under the spec of the last apply: the new spec,
				// not a change outside tend, makes it read as absent, as
				// when absent is switched off. Create makes it exist, and
				// the record keeps its undo data and ownership.
				ch := base
				ch.Action = Update
				ch.Diff = diff(nil, it.desired, nil)
				it.change, it.recreate = &ch, true
				break
			}
			// An ignored attribute is still changed when the config changed
			// it, i.e. when the desired value differs from the one recorded
			// at the last apply.
			ignoredUnlessConfigChanged := func(attr string) bool {
				return lc.Ignores(attr) && reflect.DeepEqual(it.desired[attr], it.rec.Observed[attr])
			}
			if d := diff(it.live, it.desired, ignoredUnlessConfigChanged); len(d) > 0 {
				ch := base
				ch.Action, ch.Diff = Update, d
				it.change = &ch
			}
		}

		if ch := it.change; ch != nil && (ch.Action == Create || ch.Action == Update || ch.Action == Replace) {
			pv, err := it.typ.Preview(c, it.spec)
			if err != nil {
				return nil, fmt.Errorf("%s: preview: %w", addr, err)
			}
			ch.TextDiff, ch.Sensitive = pv.TextDiff, pv.Sensitive
		}
		if it.movedFrom != "" {
			if it.change == nil {
				it.change = &Change{Address: addr, Type: it.res.Type, ID: it.id, Action: Move}
			}
			it.change.MovedFrom = it.movedFrom
		}
		// A path that another type managed until now: that resource goes
		// first. What it leaves behind (nothing, a restored original, or a
		// forgotten resource) is what this one adopts.
		if rec := orphanPaths[it.id]; len(it.deleteFirst) == 0 && it.typ.ClaimsPath && rec != nil && !taken[rec] && it.change != nil &&
			(it.change.Action == Create || it.change.Action == Replace) {
			taken[rec] = true
			it.deleteFirst = []*state.Record{rec}
			adoptLeft(it, rec)
		}
	}
	// A delete-first record whose identity another item takes, as when two
	// resources swap identities, is removed before that item is created,
	// which adopts what the removal leaves: otherwise that item takes what
	// the record manages for an original, and the record's removal then
	// undoes what the item just did.
	byID := map[string]*item{}
	for _, it := range items {
		byID[it.res.Type+" "+it.id] = it
	}
	for i, it := range items {
		if len(it.deleteFirst) != 1 || it.deleteFirst[0] != it.rec {
			continue
		}
		to := byID[it.rec.Type+" "+it.rec.ID]
		if to == nil || to.change == nil {
			continue
		}
		adoptLeft(to, it.rec)
		if slices.Index(items, to) < i {
			to.deleteFirst = append(to.deleteFirst, it.rec)
			it.deleteFirst = nil
		}
	}

	actions := map[string]Action{}
	removal := func(rec *state.Record) (Action, error) {
		a := Delete
		if rec.Lifecycle.OnRemove == graph.OnRemoveForget {
			a = Forget
		}
		// Replacing a resource with prevent_destroy was refused above.
		if a == Delete && rec.Lifecycle.PreventDestroy {
			return "", fmt.Errorf("%s: removed from config, but it has prevent_destroy", rec.Address)
		}
		actions[recKey(rec)] = a
		return a, nil
	}

	// Records that leave the config are deleted first, dependents before
	// what they depend on, so what replaces them finds the host clear and a
	// resource they triggered reacts to their removal. Replaced records, and
	// records deposed by an interrupted run, are deleted last, once their
	// replacements exist.
	var orphanRecs, late []*state.Record
	for addr, rec := range st.Resources {
		if taken[rec] {
			continue
		}
		it, ok := byAddr[addr]
		switch {
		case !ok:
			orphanRecs = append(orphanRecs, rec)
		case it.change != nil && it.change.Action == Replace:
			late = append(late, rec)
		}
	}
	late = deleteOrder(append(late, st.Deposed...))
	orphanRecs = deleteOrder(orphanRecs)
	deleting := map[string]bool{}
	for _, rec := range orphanRecs {
		a, err := removal(rec)
		if err != nil {
			return nil, err
		}
		p.Changes = append(p.Changes, Change{Address: rec.Address, Type: rec.Type, ID: rec.ID, Action: a})
		if a == Delete {
			deleting[rec.Address] = true
		}
	}

	// Triggers fire when a resource they list, now or at the last apply, is
	// created, updated, replaced, triggered or deleted. A resource that is
	// itself being created or replaced starts fresh and needs no trigger.
	for _, it := range items {
		if !it.typ.Triggerable() {
			continue
		}
		sources := slices.Clone(it.res.Triggers)
		if it.rec != nil {
			for _, src := range it.rec.Triggers {
				if !slices.Contains(sources, src) {
					sources = append(sources, src)
				}
			}
		}
		var by []string
		for _, src := range sources {
			s := byAddr[src]
			if deleting[src] || (s != nil && s.change != nil && s.change.Action != Move) {
				by = append(by, src)
			}
		}
		if len(by) == 0 {
			continue
		}
		switch {
		case it.change == nil:
			it.change = &Change{Address: it.res.Address(), Type: it.res.Type, ID: it.id, Action: Trigger, TriggeredBy: by}
		case (it.change.Action == Update && !it.recreate) || it.change.Action == Move:
			it.change.TriggeredBy = by
		}
	}

	for _, it := range items {
		for _, rec := range it.deleteFirst {
			a, err := removal(rec)
			if err != nil {
				return nil, err
			}
			// An item's own old record is announced by its Replace.
			if own := byAddr[rec.Address]; own == nil || own.rec != rec {
				p.Changes = append(p.Changes, Change{Address: rec.Address, Type: rec.Type, ID: rec.ID, Action: a})
			}
		}
		if it.change != nil {
			p.Changes = append(p.Changes, *it.change)
		}
	}
	for _, rec := range late {
		if _, err := removal(rec); err != nil {
			return nil, err
		}
		// A replace change already announces the delete of the record it
		// replaces; a deposed record is announced here.
		if it, ok := byAddr[rec.Address]; ok && it.rec == rec {
			continue
		}
		p.Changes = append(p.Changes, Change{Address: rec.Address, Type: rec.Type, ID: rec.ID, Action: actions[recKey(rec)]})
	}

	return &planned{plan: p, items: items, orphans: orphanRecs, late: late, actions: actions, deleted: map[*state.Record]bool{}}, nil
}

// adoptLeft sets the item's Adopt flag from rec, a record with the item's
// identity that is removed before the item is created: the item adopts
// what that removal leaves, an original put back or a forgotten resource,
// and creates anew what it deletes.
func adoptLeft(it *item, rec *state.Record) {
	it.change.Adopt = rec.Ownership == state.Adopted || rec.Lifecycle.OnRemove == graph.OnRemoveForget
	if !it.change.Adopt {
		it.change.Diff = diff(nil, it.desired, nil)
	}
}

// readSince returns what to compare for drift: the observation recorded at
// the last apply and the resource as it is now, and whether it exists now.
// Both are read under the spec of the last apply, so a spec that starts or
// stops observing an attribute changes nothing on the host, and both are
// shown as the new spec shows them (resource.Concealer), so a value the new
// spec hides never appears. The new spec's reading is used when the stored
// spec does not decode, equals the new spec once normalized, or cannot be
// read; and its values, when the resource is absent under the stored spec.
// Drift is a report: an obsolete spec must never fail a plan.
func readSince(c *resource.Ctx, it *item) (was, now map[string]any, exists bool) {
	was, now, exists = it.rec.Observed, it.live, it.exists
	if bytes.Equal(it.rec.Spec, it.res.Spec) {
		return
	}
	old, err := it.typ.Decode(it.rec.Spec)
	if err != nil || reflect.DeepEqual(old, it.spec) {
		return
	}
	live, ok, err := it.typ.Read(c, old)
	if err != nil {
		return
	}
	was = it.typ.Conceal(old, it.spec, was)
	if !ok {
		return was, now, false
	}
	return was, it.typ.Conceal(old, it.spec, live), true
}

// recKey identifies a record among current and deposed ones.
func recKey(r *state.Record) string { return r.Address + " " + r.ID }

// deleteOrder sorts records so that each comes before the records it
// depends on, and otherwise in reverse of the order tend created or adopted
// them: removal undoes the last change first. Changes that overlap on the
// host, such as two lines deleted from one file by instances of one
// for_each, which no depends_on can order, are then undone exactly.
func deleteOrder(recs []*state.Record) []*state.Record {
	sort.Slice(recs, func(i, j int) bool {
		if recs[i].Serial != recs[j].Serial {
			return recs[i].Serial > recs[j].Serial
		}
		return recs[i].Address < recs[j].Address
	})
	byAddr := map[string][]*state.Record{}
	for _, r := range recs {
		byAddr[r.Address] = append(byAddr[r.Address], r)
	}
	done := map[*state.Record]bool{}
	var out []*state.Record
	var visit func(r *state.Record)
	visit = func(r *state.Record) {
		if done[r] {
			return
		}
		done[r] = true
		// Everything that depends on r must be deleted before r.
		for _, other := range recs {
			for _, d := range other.DependsOn {
				if d == r.Address {
					visit(other)
				}
			}
		}
		out = append(out, r)
	}
	for _, r := range recs {
		visit(r)
	}
	return out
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
	ra, _ := json.Marshal(a)
	rb, _ := json.Marshal(b)
	return string(ra) == string(rb)
}
