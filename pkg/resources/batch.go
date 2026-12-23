package resources

import (
	"slices"

	"github.com/pimlicolabs/tendctl/pkg/resource"
)

// batch is an install of several packages by one command (resource.Batcher),
// for the Create of each, which comes after it.
type batch struct {
	names  []string // as the config has them, in order
	failed bool
}

// newBatch keeps a batch of the type for the run.
func newBatch(c *resource.Ctx, typ string, names []string, failed bool) {
	all := resource.RunValue[[]batch](c, typ+" batches")
	*all = append(*all, batch{names, failed})
}

// batchOf returns the type's batch that name was in, or a zero one.
func batchOf(c *resource.Ctx, typ, name string) batch {
	all := *resource.RunValue[[]batch](c, typ+" batches")
	i := slices.IndexFunc(all, func(b batch) bool { return slices.Contains(b.names, name) })
	if i < 0 {
		return batch{}
	}
	return all[i]
}

// installed reports whether the batch installed its packages, and logs that
// for name, whose own Create runs none of it. The first one's log has the
// command.
func (b batch) installed(c *resource.Ctx, name string) bool {
	if len(b.names) == 0 || b.failed {
		return false
	}
	if name != b.names[0] {
		c.Logf("installed together with %s", b.names[0])
	}
	return true
}

// last reports whether name is the last package of the batch.
func (b batch) last(name string) bool {
	return len(b.names) > 0 && name == b.names[len(b.names)-1]
}
