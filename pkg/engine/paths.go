package engine

import (
	"cmp"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/pimlicolabs/tendctl/pkg/resource"
	"github.com/pimlicolabs/tendctl/pkg/state"
)

// checkFiles fails when two resources in the config have one path and at
// least one of them writes a whole file there (resource.FileOwner): they
// would rewrite each other on every apply, and removing one would delete the
// other's. Resources that share a directory, such as an archive extracted
// into a directory resource's, and those that edit part of a file
// (resource.FileEditor) are fine, as long as they name it by one path: two
// that lead to it, one through a symlink, or, on macOS, in another spelling,
// always fail, since the IDs of two resources that manage the same thing would
// differ.
//
// Links are read as they are now, before any that the apply makes or changes.
// Two paths that lead to one file through a link it changes pass: they may
// lead to two after it.
func checkFiles(c *resource.Ctx, items []*item, links *planLinks) error {
	type holder struct {
		addr, path  string
		file, edits bool
	}
	at := map[string][]holder{}
	add := func(real string, h holder) error {
		key := resource.PathKey(real)
		for _, other := range at[key] {
			switch {
			case other.path != h.path:
				if links.change(other.path, other.edits) || links.change(h.path, h.edits) {
					continue
				}
				return fmt.Errorf("%s and %s both manage %s, as %s and %s: use one path", other.addr, h.addr, real, other.path, h.path)
			case (h.file || other.file) && !h.edits && !other.edits:
				return fmt.Errorf("%s and %s both manage %s: keep one", other.addr, h.addr, h.path)
			}
		}
		at[key] = append(at[key], h)
		return nil
	}
	for _, it := range items {
		files, err := it.typ.OwnedFiles(c, it.spec)
		if err != nil {
			return fmt.Errorf("%s: %w", it.res.Address(), err)
		}
		paths := slices.Clone(files)
		if it.typ.ClaimsPath && !slices.Contains(files, it.id) {
			paths = append(paths, it.id)
		}
		for _, p := range paths {
			if err := add(resource.RealEntry(p), holder{addr: it.res.Address(), path: p, file: slices.Contains(files, p)}); err != nil {
				return err
			}
		}
		if p := it.typ.EditedFile(it.spec); p != "" {
			if err := add(resource.RealFile(p), holder{addr: it.res.Address(), path: p, edits: true}); err != nil {
				return err
			}
		}
	}
	return nil
}

// checkAbsent fails when a resource that keeps something off the host
// (resource.Absenter) contradicts the config: another resource manages
// something at its path, or under it, which that deletes and the other puts
// back, or cannot; or it has prevent_destroy. Two that keep one path clear, or
// one in the other, agree.
func checkAbsent(items []*item, names pathNames) error {
	for _, it := range items {
		if !it.absent {
			continue
		}
		addr := it.res.Address()
		if it.res.Lifecycle.PreventDestroy {
			return fmt.Errorf("%s has absent, which deletes what is at %s, and prevent_destroy, which forbids that: drop one", addr, it.id)
		}
		for _, other := range items {
			if other.absent {
				continue
			}
			for _, p := range other.paths {
				if names.within(p, it.id) {
					return fmt.Errorf("%s keeps %s absent, but %s manages %s: drop one", addr, it.id, other.res.Address(), p)
				}
			}
		}
	}
	return nil
}

// realID is the ID of a resource with the path in it resolved: that of its
// entry for a type that claims it, and of the file it leads to for one that
// edits that. The ID of any other type is returned as it is.
func realID(t *resource.Type, spec any, id string) string {
	if t.ClaimsPath {
		return resource.RealEntry(id)
	}
	if p := t.EditedFile(spec); p != "" {
		return resource.RealFile(p) + strings.TrimPrefix(id, p)
	}
	return id
}

// planLinks tells which symlinks on the host the apply changes, as far as the
// plan can see before it reads the resources.
type planLinks struct {
	c     *resource.Ctx
	reg   resource.Registry
	items []*item
	st    *state.State
}

// change reports whether the apply changes a symlink on the way to path, for
// edits also at path itself: path may lead elsewhere after it.
func (l *planLinks) change(path string, edits bool) bool {
	if !edits {
		path = filepath.Dir(path)
	}
	return slices.ContainsFunc(resource.Links(path), l.changes)
}

// changes reports whether the apply changes the symlink at link: a resource
// there, or one that puts its own content above it (resource.Refiller), has
// something to do, or a record at or above it leaves the config.
func (l *planLinks) changes(link string) bool {
	above := func(real string) bool { return strings.HasPrefix(link, real+"/") }
	stays := map[string]bool{}
	for _, it := range l.items {
		if !it.typ.ClaimsPath {
			continue
		}
		real := resource.RealEntry(it.id)
		stays[it.res.Type+" "+real] = true
		if real == link {
			return l.pending(it)
		}
		if it.typ.Refills() && above(real) && l.pending(it) {
			return true
		}
	}
	return slices.ContainsFunc(allRecords(l.st), func(rec *state.Record) bool {
		t, ok := l.reg[rec.Type]
		if !ok || !t.ClaimsPath {
			return false
		}
		real := resource.RealEntry(rec.ID)
		return (real == link || above(real)) && !stays[rec.Type+" "+real]
	})
}

// pending reports whether the host differs from what the item wants.
func (l *planLinks) pending(it *item) bool {
	live, exists, err := it.typ.Read(l.c, it.spec)
	if err != nil || !exists {
		return true
	}
	desired, err := it.typ.Desired(l.c, it.spec)
	return err != nil || len(diff(live, desired, nil)) > 0
}

// sameByAnotherPath gives a record whose identity no item has, but which
// manages what an item does by another path, that item's ID: the item goes on
// with it, as when the config writes /usr/bin/x for /bin/x. As another
// identity it would be replaced, and deleting the old path would delete what
// the new one had just made. When the apply changes a link that the item's
// path leads through, it will not be the same thing: the record is replaced. So
// is one of what a link took the place of (linkedOver), unless the item has a
// record: then it is a second one of the same thing.
func sameByAnotherPath(reg resource.Registry, items []*item, st *state.State, links *planLinks) {
	ids, byReal := map[string]bool{}, map[string]*item{}
	for _, it := range items {
		ids[it.res.Type+" "+it.id] = true
		byReal[it.res.Type+" "+realID(it.typ, it.spec, it.id)] = it
	}
	recorded := map[string]bool{}
	for _, rec := range allRecords(st) {
		recorded[rec.Type+" "+rec.ID] = true
	}
	for _, rec := range allRecords(st) {
		t, ok := reg[rec.Type]
		if !ok || ids[rec.Type+" "+rec.ID] {
			continue
		}
		it, ok := byReal[rec.Type+" "+recordRealID(t, rec)]
		if !ok || linkedOver(t, rec) && !recorded[rec.Type+" "+it.id] {
			continue
		}
		path, edits := it.id, false
		if !t.ClaimsPath {
			path, edits = t.EditedFile(it.spec), true
		}
		if path == "" || !links.change(path, edits) {
			rec.ID = it.id
		}
	}
}

// pathNames holds the names of the paths that the config and the records
// manage. A path has more than one when a symlink leads to it: the one it is
// written with, the one that resolves to (resource.RealEntry), and one under
// each directory above it that is managed by another path. Types look paths
// up in c.Managed by any of them, and claimed ones in c.Declared.
type pathNames struct {
	real  map[string]string   // each name to what it resolves to
	names map[string][]string // each resolved path to its names, itself too
	// records holds each record's recordRealID as the plan found it.
	records map[*state.Record]string
}

// of returns the names of path, which is one of them.
func (n pathNames) of(path string) []string { return n.names[n.real[path]] }

// within reports whether path is dir or in it, by any of its names.
func (n pathNames) within(path, dir string) bool {
	return slices.ContainsFunc(n.of(path), func(p string) bool { return p == dir || strings.HasPrefix(p, dir+"/") })
}

// mark adds every name of path to set.
func (n pathNames) mark(set map[string]bool, path string) {
	for _, p := range n.of(path) {
		set[p] = true
	}
}

// without is c in which nothing manages paths.
func (n pathNames) without(c *resource.Ctx, paths []string) *resource.Ctx {
	v := *c
	v.Managed = maps.Clone(c.Managed)
	for _, path := range paths {
		for _, p := range n.of(path) {
			delete(v.Managed, p)
		}
	}
	return &v
}

func (n pathNames) add(name, real string) {
	if _, ok := n.real[name]; !ok {
		n.real[name] = real
		n.names[real] = append(n.names[real], name)
	}
}

// pathNames collects the names of the items' and the records' paths.
func (e *Engine) pathNames(c *resource.Ctx, items []*item, st *state.State) pathNames {
	n := pathNames{real: map[string]string{}, names: map[string][]string{}, records: map[*state.Record]string{}}
	// linked holds the claimed paths that lead through a symlink.
	linked := map[string]string{}
	add := func(claimed bool, id string, paths []string) {
		for _, p := range paths {
			real := resource.RealEntry(p)
			n.add(real, real)
			n.add(p, real)
			if claimed && p == id && p != real {
				linked[p] = real
			}
		}
	}
	for _, it := range items {
		add(it.typ.ClaimsPath, it.id, it.paths)
	}
	for _, rec := range append(allRecords(st), st.Forgotten...) {
		if t, ok := e.Registry[rec.Type]; ok {
			add(t.ClaimsPath, rec.ID, recordPaths(c, t, rec))
			if at := t.MadeAt(rec.Data); at != "" && n.real[at] == "" {
				add(false, "", []string{at})
			}
			n.records[rec] = recordRealID(t, rec)
		}
	}
	for name, dir := range linked {
		for _, real := range slices.Collect(maps.Keys(n.names)) {
			if rest, ok := strings.CutPrefix(real, dir+"/"); ok {
				n.add(name+"/"+rest, real)
			}
		}
	}
	return n
}

// recordRealID is realID of a record, but for the path its data says it was
// made at (resource.Placed): moving a link on the way to the record's own path
// does not change that.
func recordRealID(t *resource.Type, rec *state.Record) string {
	at := t.MadeAt(rec.Data)
	if t.ClaimsPath {
		return resource.RealEntry(cmp.Or(at, rec.ID))
	}
	spec, err := t.Decode(rec.Spec)
	if err != nil {
		return rec.ID
	}
	if p := t.EditedFile(spec); p != "" && at != "" {
		return resource.RealFile(at) + strings.TrimPrefix(rec.ID, p)
	}
	return realID(t, spec, rec.ID)
}

// linkedOver reports whether a link took the place of what the record made, or
// of a directory above it: what that leads to is not the record's to delete.
func linkedOver(t *resource.Type, rec *state.Record) bool {
	at := t.MadeAt(rec.Data)
	if at == "" {
		return false
	}
	if t.ClaimsPath {
		return !resource.SamePath(resource.RealEntry(at), at)
	}
	return !resource.SamePath(resource.RealFile(at), at)
}

// fileRecords returns the records that hold each file, by its
// resource.RealEntry: those whose type writes it whole for the spec they were
// last applied with.
func (e *Engine) fileRecords(c *resource.Ctx, st *state.State) map[string][]*state.Record {
	held := map[string][]*state.Record{}
	for _, rec := range allRecords(st) {
		t, ok := e.Registry[rec.Type]
		if !ok {
			continue
		}
		spec, err := t.Decode(rec.Spec)
		if err != nil {
			continue
		}
		files, _ := t.OwnedFiles(c, spec)
		for _, p := range files {
			real := resource.RealEntry(p)
			held[real] = append(held[real], rec)
		}
	}
	return held
}

// madeFilesOf returns the files that the item writes whole and that are on the
// host, by the record through which tend made each, or nil unless it made them
// all: made gives the records of a file, or none. No other resource in the
// config writes them (checkFiles), so none that made them goes on with them. A
// path through a link that the apply changes leads to another file after it,
// and a file that hides another (resource.FileHider) is not all there was of the
// resource.
func madeFilesOf(c *resource.Ctx, it *item, links *planLinks, made func(file string) []*state.Record) map[*state.Record][]string {
	files, err := it.typ.OwnedFiles(c, it.spec)
	if err != nil {
		return nil
	}
	found := map[*state.Record][]string{}
	for _, p := range files {
		if _, err := os.Lstat(p); errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if links.change(p, false) {
			return nil
		}
		recs := made(resource.RealEntry(p))
		if len(recs) == 0 {
			return nil
		}
		for _, rec := range recs {
			found[rec] = append(found[rec], p)
		}
	}
	if len(found) == 0 {
		return nil
	}
	if hides, err := it.typ.HidesFile(c, it.spec); err != nil || hides {
		return nil
	}
	return found
}

// madeFile reports whether tend made, through rec, the file that rec holds: it
// owns rec, and would delete the file with it without asking. A setting's file
// can have been there before. So can what is at the path by now, when a link on
// the way was moved since rec was made, or when it is not as the last apply left
// it: someone can have put their own file there. A resource.FileChecker tells that by
// its files alone. For another type nothing says which of its attributes do, so any
// that differs counts.
func (e *Engine) madeFile(c *resource.Ctx, rec *state.Record) bool {
	t := e.Registry[rec.Type]
	spec, err := t.Decode(rec.Spec)
	if err != nil || rec.Ownership != state.Owned || t.IsSetting(c, spec) {
		return false
	}
	files, err := t.OwnedFiles(c, spec)
	if err != nil {
		return false
	}
	at := t.MadeAt(rec.Data)
	if at != "" && !slices.ContainsFunc(files, func(p string) bool { return resource.SamePath(resource.RealEntry(p), at) }) {
		return false
	}
	if t.ChecksFiles() {
		unchanged, err := t.FilesUnchanged(c, spec, rec.Observed)
		return err == nil && unchanged
	}
	live, exists, err := t.Read(c, spec)
	return err == nil && exists && len(diff(rec.Observed, live, nil)) == 0
}

// notIts says why a delete of rec would take what is not rec's, or is "": a
// resource of its type in the config has by now what the delete acts on, or
// links made or changed in this run lead there to something else than when the
// plan was made. For a type that records where it made rec, only a link that
// took the place of what is there does.
func (pl *planned) notIts(t *resource.Type, rec *state.Record) string {
	real := recordRealID(t, rec)
	if was := pl.plan.names.records[rec]; !resource.SamePath(real, was) {
		// The ID of an edit goes on with text of the file, which may be hidden.
		if spec, err := t.Decode(rec.Spec); err == nil && !t.ClaimsPath {
			edit := strings.TrimPrefix(rec.ID, t.EditedFile(spec))
			was, real = strings.TrimSuffix(was, edit), strings.TrimSuffix(real, edit)
		}
		return fmt.Sprintf("it led to %s and now leads to %s", was, real)
	}
	for _, it := range pl.items {
		// Resolving a path keeps its last element.
		if t.ClaimsPath && !resource.SameName(filepath.Base(it.id), filepath.Base(real)) {
			continue
		}
		if it.there && it.res.Type == rec.Type && realID(it.typ, it.spec, it.id) == real {
			return it.res.Address() + " manages it"
		}
	}
	return ""
}

// release lets rec's removal delete what is at its paths that a resource
// still to be made there wants, as when the config changes the type: nothing
// there is that resource's yet. Until the paths it returns leave c.Leaving,
// they are among those only records leaving the config hold. A path at which
// a link made in this run leads to such a resource's own is managed from now
// on.
func (pl *planned) release(c *resource.Ctx, t *resource.Type, rec *state.Record) []string {
	var paths, released []string
	if t.ClaimsPath {
		paths = append(paths, rec.ID, recordRealID(t, rec))
	}
	if spec, err := t.Decode(rec.Spec); err == nil {
		files, _ := t.OwnedFiles(c, spec)
		paths = append(paths, files...)
	}
	for _, path := range paths {
		if pl.holds(path) {
			c.Managed[path] = true
			delete(c.Leaving, path)
			continue
		}
		for _, p := range pl.plan.names.of(path) {
			if !c.Leaving[p] {
				c.Leaving[p] = true
				released = append(released, p)
			}
		}
	}
	return released
}

// keepForgotten puts what the plan forgets among the paths that stay, for one
// delete, and returns what takes it out again: only a removal leaves it alone,
// not a directory that purges what nothing in the config manages.
func (pl *planned) keepForgotten(c *resource.Ctx) (undo func()) {
	var managed, leaving []string
	for _, p := range pl.forgotten {
		if !c.Managed[p] {
			c.Managed[p] = true
			managed = append(managed, p)
		}
		if c.Leaving[p] {
			delete(c.Leaving, p)
			leaving = append(leaving, p)
		}
	}
	return func() {
		for _, p := range managed {
			delete(c.Managed, p)
		}
		for _, p := range leaving {
			c.Leaving[p] = true
		}
	}
}
