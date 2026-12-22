package engine

import (
	"fmt"
	"slices"

	"github.com/pimlicolabs/tendctl/pkg/resource"
	"github.com/pimlicolabs/tendctl/pkg/state"
)

// checkFiles fails when two resources in the config have one path and at
// least one of them writes a whole file there (resource.FileOwner): they
// would rewrite each other on every apply, and removing one would delete the
// other's. Resources that share a directory, such as an archive extracted
// into a directory resource's, and those that edit part of a file are fine.
func checkFiles(c *resource.Ctx, items []*item) error {
	type holder struct {
		it   *item
		file bool
	}
	at := map[string][]holder{}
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
			h := holder{it, slices.Contains(files, p)}
			for _, other := range at[p] {
				if h.file || other.file {
					return fmt.Errorf("%s and %s both manage %s: keep one", other.it.res.Address(), it.res.Address(), p)
				}
			}
			at[p] = append(at[p], h)
		}
	}
	return nil
}

// release lets rec's removal delete what is at its paths that a resource
// still to be made there wants, as when the config changes the type: nothing
// there is that resource's yet. Until the paths it returns leave c.Leaving,
// they are among those only records leaving the config hold.
func (pl *planned) release(c *resource.Ctx, t *resource.Type, rec *state.Record) []string {
	var paths, released []string
	if t.ClaimsPath {
		paths = append(paths, rec.ID)
	}
	if spec, err := t.Decode(rec.Spec); err == nil {
		files, _ := t.OwnedFiles(c, spec)
		paths = append(paths, files...)
	}
	for _, p := range paths {
		if !c.Leaving[p] && !pl.holds(p) {
			c.Leaving[p] = true
			released = append(released, p)
		}
	}
	return released
}
