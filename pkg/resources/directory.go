package resources

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/bmatcuk/doublestar/v4"
	"github.com/pimlicolabs/tendctl/pkg/resource"
	"github.com/pimlicolabs/tendctl/pkg/state"
)

// DirectorySpec is a directory.
type DirectorySpec struct {
	Path           string   `hcl:"path" json:"path" doc:"Absolute path of the directory. Missing parents are created with mode 0755 and the directory's owner and group, and are left in place when the directory is removed."`
	Mode           string   `hcl:"mode,optional" json:"mode,omitempty" doc:"Permissions as four octal digits. Default \"0755\"."`
	Owner          string   `hcl:"owner,optional" json:"owner,omitempty" doc:"Owning user. Default \"root\"."`
	Group          string   `hcl:"group,optional" json:"group,omitempty" doc:"Owning group. Default \"root\"."`
	PurgeUnmanaged bool     `hcl:"purge_unmanaged,optional" json:"purge_unmanaged,omitempty" doc:"Delete every entry in the directory that no resource manages: no file, directory or symlink is at it, and no other resource edits or writes it."`
	PurgeExclude   []string `hcl:"purge_exclude,optional" json:"purge_exclude,omitempty" doc:"Entries purge_unmanaged keeps although no resource manages them, such as the __pycache__ a Python program writes beside its modules: names, or patterns over names as fileset takes them (*, ?, [abc], {a,b}). They are not shown as unmanaged. Omit it to purge every unmanaged entry."`
	// Attributes has no omitempty: null (not managed) and [] (none set)
	// differ.
	Attributes []string `hcl:"attributes,optional" json:"attributes" doc:"Inode flags, as chattr sets them: any of \"immutable\", \"append_only\", \"nodump\" and \"noatime\". The directory has exactly those listed, and [] clears them; omit it to leave them as they are. tend lifts immutable and append_only to change the directory, then sets them again, and to remove it. No path tend manages may be inside an immutable or append-only directory."`
}

func (s *DirectorySpec) Normalize() error {
	if err := checkPath(s.Path); err != nil {
		return err
	}
	if len(s.PurgeExclude) > 0 && !s.PurgeUnmanaged {
		return fmt.Errorf("purge_exclude needs purge_unmanaged = true")
	}
	for _, p := range s.PurgeExclude {
		switch {
		case p == "":
			return fmt.Errorf("purge_exclude has an empty pattern")
		case strings.Contains(p, "/"):
			return fmt.Errorf("purge_exclude pattern %q has a /: patterns match the names of the directory's own entries", p)
		case !doublestar.ValidatePattern(p):
			return fmt.Errorf("purge_exclude pattern %q is not valid", p)
		}
	}
	m := s.meta()
	if err := checkMeta(&m, "0755"); err != nil {
		return err
	}
	s.Mode, s.Owner, s.Group = m.Mode, m.Owner, m.Group
	var err error
	s.Attributes, err = checkAttributes(s.Attributes)
	return err
}

func (s *DirectorySpec) meta() meta { return meta{Mode: s.Mode, Owner: s.Owner, Group: s.Group} }

type dirObserved struct {
	meta
	// Unmanaged lists entries a purging directory will delete.
	Unmanaged []string `json:"unmanaged,omitempty"`
	// Attributes is observed only when the spec manages them. None set
	// and [] are both absent.
	Attributes []string `json:"attributes,omitempty"`
}

type dirData struct {
	Original *meta `json:"original,omitempty"`
	// Attributes are the adopted directory's flags among the four,
	// recorded whether or not the spec manages them.
	Attributes []string `json:"attributes,omitempty"`
}

type dirImpl struct{}

// Directory manages a directory.
var Directory = resource.Define[DirectorySpec, dirObserved, dirData]("directory",
	"A directory: its permissions, its ownership and, optionally, exactly what it holds. Removing a directory tend created deletes it with everything in it, except what other resources in the config manage and the directories that hold it; use lifecycle { on_remove = \"forget\" } for directories that hold data. Removing an adopted directory restores its original permissions, ownership and attributes.",
	true, dirImpl{})

func (dirImpl) ID(s *DirectorySpec) string { return s.Path }

func (dirImpl) Read(c *resource.Ctx, s *DirectorySpec) (dirObserved, bool, error) {
	fi, err := lstat(s.Path)
	if err != nil || fi == nil {
		return dirObserved{}, false, err
	}
	if !fi.IsDir() {
		return dirObserved{}, false, fmt.Errorf("%s exists but is not a directory", s.Path)
	}
	o := dirObserved{meta: statMeta(fi)}
	if s.PurgeUnmanaged {
		if o.Unmanaged, err = unmanaged(c, s.Path, s.PurgeExclude); err != nil {
			return dirObserved{}, false, err
		}
	}
	if s.Attributes != nil {
		if o.Attributes, err = readAttributes(s.Path); err != nil {
			return dirObserved{}, false, err
		}
	}
	return o, true, nil
}

// unmanaged lists the entries of dir that no resource manages, either
// directly or by keeping something inside them, and whose names match no
// pattern in exclude. A path that a record leaving the config deletes is
// left to that record, but keeps nothing above it.
func unmanaged(c *resource.Ctx, dir string, exclude []string) ([]string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, e := range entries {
		p := filepath.Join(dir, e.Name())
		if !c.Managed[p] && !stayingUnder(c, p) && !excluded(e.Name(), exclude) {
			out = append(out, e.Name())
		}
	}
	sort.Strings(out)
	return out, nil
}

// excluded reports whether name matches a pattern in exclude.
func excluded(name string, exclude []string) bool {
	for _, p := range exclude {
		if doublestar.MatchUnvalidated(p, name) {
			return true
		}
	}
	return false
}

func (dirImpl) Desired(c *resource.Ctx, s *DirectorySpec) (dirObserved, error) {
	// A locked directory refuses every write in it: the config contradicts
	// itself when it manages a path inside one. A path whose record leaves
	// the config is removed before the directory is locked.
	if what, _ := lockWords(attrBits(s.Attributes)); what != "" && c != nil {
		var inside []string
		for p := range c.Managed {
			if p != s.Path && staying(c, p) && (s.Path == "/" || strings.HasPrefix(p, s.Path+"/")) {
				inside = append(inside, p)
			}
		}
		if len(inside) > 0 {
			sort.Strings(inside)
			return dirObserved{}, fmt.Errorf("directory %s is %s, so tend could not manage %s in it", s.Path, what, inside[0])
		}
	}
	return dirObserved{meta: s.meta(), Attributes: s.Attributes}, nil
}

func (dirImpl) Create(c *resource.Ctx, s *DirectorySpec, existing *dirObserved) (dirData, error) {
	converge := func() error {
		return withAttributes(s.Path, s.Attributes, func() error { return convergeDir(c, s) })
	}
	if existing == nil {
		// A failed Create leaves nothing: the directory it made goes, empty
		// as it is. Parents it made stay, as they do at removal.
		err := mkdirParents(s.Path, s.meta())
		if err == nil {
			err = converge()
		}
		if err != nil {
			if fi, _ := lstat(s.Path); fi != nil && fi.IsDir() {
				// A lock a half-taken flag change left; os.Remove says
				// if it stays.
				l, _ := liftLock(s.Path)
				err = errors.Join(err, os.Remove(s.Path))
				l.release()
			}
			return dirData{}, err
		}
		return dirData{}, nil
	}
	flags, _, err := readFlags(s.Path)
	if err != nil {
		return dirData{}, err
	}
	m := existing.meta
	d := dirData{Original: &m, Attributes: attrNames(flags)}
	if err := converge(); err != nil {
		// Put back what changed, as a removal would.
		if fi, lerr := lstat(s.Path); lerr == nil && fi != nil {
			err = errors.Join(err, restoreMeta(s.Path, fi, m, managedOriginal(s.Attributes, d.Attributes)))
		}
		return dirData{}, err
	}
	return d, nil
}

// mkdirParents creates path and its missing parents; the parents get mode
// 0755 and m's owner and group, so a directory in a home directory does not
// leave root-owned parents behind. applyMeta sets path's own metadata.
func mkdirParents(path string, m meta) error {
	if fi, err := os.Stat(path); err == nil {
		if !fi.IsDir() {
			return fmt.Errorf("%s exists but is not a directory", path)
		}
		return nil
	}
	parent := filepath.Dir(path)
	if parent != path {
		if err := mkdirParents(parent, m); err != nil {
			return err
		}
	}
	if err := refuseLockedDir(parent); err != nil {
		return err
	}
	if err := os.Mkdir(path, 0o700); err != nil && !os.IsExist(err) {
		return err
	}
	return applyMeta(path, meta{Mode: "0755", Owner: m.Owner, Group: m.Group})
}

func (dirImpl) Update(c *resource.Ctx, s *DirectorySpec, _ dirObserved, _ dirData) error {
	return withAttributes(s.Path, s.Attributes, func() error { return convergeDir(c, s) })
}

func convergeDir(c *resource.Ctx, s *DirectorySpec) error {
	if err := applyMeta(s.Path, s.meta()); err != nil {
		return err
	}
	if !s.PurgeUnmanaged {
		return nil
	}
	names, err := unmanaged(c, s.Path, s.PurgeExclude)
	if err != nil {
		return err
	}
	for _, n := range names {
		c.Logf("purge %s", filepath.Join(s.Path, n))
		if err := removeTree(filepath.Join(s.Path, n)); err != nil {
			return err
		}
	}
	return nil
}

func (dirImpl) Delete(c *resource.Ctx, s *DirectorySpec, d dirData) error {
	own := state.Owned // TODO(ownership): remove
	if own != state.Adopted {
		return removeUnlocked(s.Path, s.Attributes != nil, func(path string) error { return removeTreeKeeping(c, path) })
	}
	fi, err := lstat(s.Path)
	if err != nil || fi == nil {
		return err
	}
	return restoreMeta(s.Path, fi, *d.Original, managedOriginal(s.Attributes, d.Attributes))
}

// removeTreeKeeping removes path with everything in it, except what
// resources in the config manage and the directories that hold it, such as
// a directory moved into its own old path: those stay, unmanaged, as the
// parents a directory creates do.
func removeTreeKeeping(c *resource.Ctx, path string) error {
	fi, err := lstat(path)
	if err != nil || fi == nil {
		return err
	}
	if !fi.IsDir() || !stayingUnder(c, path) {
		return removeTree(path)
	}
	entries, err := os.ReadDir(path)
	if err != nil {
		return err
	}
	for _, e := range entries {
		p := filepath.Join(path, e.Name())
		if staying(c, p) {
			c.Logf("keeping %s: %s needs it", path, p)
			continue
		}
		if err := removeTreeKeeping(c, p); err != nil {
			return err
		}
	}
	return nil
}
