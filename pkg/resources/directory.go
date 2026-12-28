package resources

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/bmatcuk/doublestar/v4"
	"golang.org/x/sys/unix"

	"github.com/pimlicolabs/tendctl/pkg/resource"
)

// DirectorySpec is a directory.
type DirectorySpec struct {
	Path           string   `hcl:"path" json:"path" doc:"Absolute path of the directory. Missing parents are created with mode 0755 and the directory's owner and group, and are left in place when the directory is removed."`
	Mode           string   `hcl:"mode,optional" json:"mode,omitempty" doc:"Permissions as four octal digits. Default \"0755\"."`
	Owner          string   `hcl:"owner,optional" json:"owner,omitempty" doc:"Owning user. Default \"root\"."`
	Group          string   `hcl:"group,optional" json:"group,omitempty" doc:"Owning group. Default \"root\", on macOS \"wheel\"."`
	PurgeUnmanaged bool     `hcl:"purge_unmanaged,optional" json:"purge_unmanaged,omitempty" doc:"Delete every entry in the directory that no resource manages: no file, directory or symlink is at it, and no other resource edits or writes it."`
	PurgeExclude   []string `hcl:"purge_exclude,optional" json:"purge_exclude,omitempty" doc:"Entries purge_unmanaged keeps although no resource manages them, such as the __pycache__ a Python program writes beside its modules: names, or patterns over names as fileset takes them (*, ?, [abc], {a,b}). They are not shown as unmanaged. Omit it to purge every unmanaged entry."`
	// Attributes has no omitempty: null (not managed) and [] (none set)
	// differ.
	Attributes []string `hcl:"attributes,optional" json:"attributes" doc:"Inode flags of Linux, as chattr sets them (macOS has none of them): any of \"immutable\", \"append_only\", \"nodump\" and \"noatime\". The directory has exactly those listed, and [] clears them; omit it to leave them as they are. tend lifts immutable and append_only to change the directory, then sets them again, and to remove it. No path tend manages may be inside an immutable or append-only directory."`
	Absent     bool     `hcl:"absent,optional" json:"absent,omitempty" doc:"Make sure no directory is at path: one that is there is deleted with everything in it, whoever made it, and again if it comes back, but never before a plan has listed what is in it: one that comes during an apply is deleted by the next. The plan fails for / and for a directory that holds tend's own state, and when another resource manages something in the directory. An apply fails while a file system is mounted in it. A file or symbolic link at path is an error. Removing the resource then changes nothing."`
}

func (s *DirectorySpec) HostDefaults(family string) {
	if s.Group == "" && !s.Absent {
		s.Group = defaultGroup(family)
	}
}

func (s *DirectorySpec) Normalize() error {
	if err := checkPath(s.Path); err != nil {
		return err
	}
	if s.Absent {
		if s.Path == "/" {
			return errors.New("tend does not delete /")
		}
		return absentExcludes(map[string]bool{
			"mode": s.Mode != "", "owner": s.Owner != "", "group": s.Group != "", "attributes": s.Attributes != nil,
			"purge_unmanaged": s.PurgeUnmanaged, "purge_exclude": s.PurgeExclude != nil,
		})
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

// dirObserved is empty when no directory is there, which absent wants.
type dirObserved struct {
	meta
	// Unmanaged lists entries a purging directory will delete.
	Unmanaged []string `json:"unmanaged,omitempty"`
	// Attributes is observed only when the spec manages them: absent, which
	// differs from [] (none set).
	Attributes []string `json:"attributes,omitzero"`
}

type dirImpl struct{}

// Directory manages a directory.
var Directory = resource.Define[DirectorySpec, dirObserved, placed]("directory",
	"A directory: its permissions, its ownership and, optionally, exactly what it holds. Removing it deletes the directory with everything in it, except what other resources in the config manage, such as an archive at the same path, what the same apply forgets, and the directories that hold either. That fails while a file system is mounted in it, unless a mount in the config mounts it. Use lifecycle { on_remove = \"forget\" } for directories that hold data.",
	true, dirImpl{})

func (dirImpl) Systems() []string { return linuxAndMacOS }

func (dirImpl) ID(s *DirectorySpec) string { return s.Path }

func (dirImpl) Absent(s *DirectorySpec) bool { return s.Absent }

func (dirImpl) DeletesTree() {}

// DeleteUnused: Delete refuses a directory in which a filesystem is mounted, and
// a service that writes in it can make it again.
func (dirImpl) DeleteUnused() {}

func (dirImpl) Read(c *resource.Ctx, s *DirectorySpec) (dirObserved, bool, error) {
	if s.Attributes != nil {
		if err := attributesWork(); err != nil {
			return dirObserved{}, false, err
		}
	}
	if s.Absent {
		e, fi, err := unwanted(s.Path, aDirectory)
		if err != nil || e == nil {
			return dirObserved{}, err == nil, err
		}
		defer e.Close()
		return dirObserved{meta: statMeta(fi)}, true, nil
	}
	e, err := walkTo(s.Path)
	if isGone(err) {
		return dirObserved{}, false, nil
	}
	if err != nil {
		return dirObserved{}, false, err
	}
	defer e.Close()
	fi, err := e.lstat()
	if err != nil || fi == nil {
		return dirObserved{}, false, err
	}
	if !fi.IsDir() {
		return dirObserved{}, false, fmt.Errorf("%s exists but is not a directory", s.Path)
	}
	o := dirObserved{meta: statMeta(fi)}
	if !s.PurgeUnmanaged && s.Attributes == nil {
		// Not opened: root may not list it, such as a home on NFS with
		// root_squash.
		return o, true, nil
	}
	d, err := e.openAsDir()
	if err != nil {
		return dirObserved{}, false, err
	}
	defer d.Close()
	if s.PurgeUnmanaged {
		if o.Unmanaged, err = unmanaged(c, d, s.Path, s.PurgeExclude); err != nil {
			return dirObserved{}, false, err
		}
	}
	if s.Attributes != nil {
		if o.Attributes, err = readAttributes(d); err != nil {
			return dirObserved{}, false, err
		}
	}
	return o, true, nil
}

// unmanaged lists the entries of d, open at dir, that no resource manages,
// either directly or by keeping something inside them, and whose names match
// no pattern in exclude. A path that a record leaving the config deletes is
// left to that record, but keeps nothing above it.
func unmanaged(c *resource.Ctx, d *os.File, dir string, exclude []string) ([]string, error) {
	names, err := d.Readdirnames(-1)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, n := range names {
		p := filepath.Join(dir, n)
		if !c.Managed[p] && !stayingUnder(c, p) && !excluded(n, exclude) {
			out = append(out, n)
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
	if s.Absent {
		return dirObserved{}, refuseTree(c, resource.RealEntry(s.Path))
	}
	// A locked directory refuses every write in it: the config contradicts
	// itself when it manages a path inside one, also to keep it absent. A path
	// whose record leaves the config is removed before the directory is locked.
	if what, _ := lockWords(attrBits(s.Attributes)); what != "" && c != nil {
		var inside []string
		for p := range c.Managed {
			if p != s.Path && !c.Leaving[p] && (s.Path == "/" || strings.HasPrefix(p, s.Path+"/")) {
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

// maxTaken is the most entries of a directory that a plan lists as deleted
// with it.
const maxTaken = 20

// Preview lists what is in a directory that is to be absent.
func (dirImpl) Preview(c *resource.Ctx, s *DirectorySpec) (resource.Preview, error) {
	if !s.Absent {
		return resource.Preview{}, nil
	}
	// Something else can be there that another resource's removal deletes
	// first.
	if fi, err := lstat(s.Path); err != nil || fi == nil || !fi.IsDir() {
		return resource.Preview{}, err
	}
	e, err := walkTo(s.Path)
	if err != nil {
		return resource.Preview{}, err
	}
	defer e.Close()
	d, err := e.openAsDir()
	if err != nil {
		return resource.Preview{}, err
	}
	defer d.Close()
	entries, err := d.ReadDir(-1)
	if err != nil {
		return resource.Preview{}, err
	}
	var names []string
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() {
			name += "/"
		}
		names = append(names, name)
	}
	sort.Strings(names)
	if more := len(names) - maxTaken; more > 0 {
		names = append(names[:maxTaken], fmt.Sprintf("and %d more", more))
	}
	return resource.Preview{Takes: names}, nil
}

// clear deletes the directory at the path of an absent one, with everything
// in it.
func (s *DirectorySpec) clear(c *resource.Ctx) (placed, error) {
	was, _ := c.Applied.(*DirectorySpec)
	return clearPath(c, s.Path, aDirectory, was != nil && was.Attributes != nil, func(e *entry) error {
		if err := errors.Join(refuseTree(c, e.path), refuseManaged(c, e.path)); err != nil {
			return err
		}
		return e.removeAll()
	})
}

func (dirImpl) Create(c *resource.Ctx, s *DirectorySpec, existing *dirObserved) (placed, error) {
	if s.Absent {
		return s.clear(c)
	}
	var err error
	if existing == nil {
		err = mkdirParents(s.Path, s.meta())
	}
	var at placed
	if err == nil {
		at, err = convergeDir(c, s)
	}
	if err == nil {
		return at, nil
	}
	if existing == nil {
		// A failed Create leaves no directory, which the next plan would
		// adopt: the one it made goes, empty as it is. Parents it made stay,
		// as they do at removal.
		err = errors.Join(err, removeFailed(s.Path))
	}
	return placed{}, err
}

// removeFailed removes the directory a failed Create made at path, if it got
// that far.
func removeFailed(path string) error {
	if fi, err := lstat(path); err != nil || fi == nil || !fi.IsDir() {
		return nil // what failed Create says why
	}
	e, err := walkTo(path)
	if err != nil {
		return err
	}
	defer e.Close()
	// A lock a half-taken flag change left is lifted.
	return e.removeUnlocked(true, e.removeEmpty)
}

// removeEmpty removes the empty directory at path.
func removeEmpty(path string) error {
	e, err := walkTo(path)
	if err != nil {
		return err
	}
	defer e.Close()
	return e.removeEmpty()
}

// mkdirParents creates path and its missing parents; the parents get mode
// 0755 and m's owner and group, so a directory in a home directory does not
// leave root-owned parents behind. convergeDir sets path's own metadata.
func mkdirParents(path string, m meta) error {
	e, err := walkToFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		if err := mkdirParents(filepath.Dir(path), m); err != nil {
			return err
		}
		e, err = walkToFile(path)
	}
	if err != nil {
		return err
	}
	defer e.Close()
	fi, err := e.lstat()
	if err != nil {
		return err
	}
	if fi != nil {
		if !fi.IsDir() {
			return fmt.Errorf("%s exists but is not a directory", path)
		}
		return nil
	}
	if link, err := lstat(path); err != nil {
		return err
	} else if link != nil && link.Mode()&fs.ModeSymlink != 0 {
		return fmt.Errorf("%s is a symlink to a missing directory", path)
	}
	if err := e.refuseLockedDir(); err != nil {
		return err
	}
	d, err := e.mkdir(0o700)
	if errors.Is(err, fs.ErrExist) {
		// Another resource made it meanwhile, on its own way down.
		return mkdirParents(path, m)
	}
	if err != nil {
		return err
	}
	defer d.Close()
	return e.applyDirMeta(d, meta{Mode: "0755", Owner: m.Owner, Group: m.Group})
}

// applyDirMeta is applyMeta for d, the directory at the entry. ACLs that may
// be another user's go (keepsACLs), and a directory is not given to someone
// who may have moved it there to get it, as ownTree does not.
func (e *entry) applyDirMeta(d *os.File, m meta) error {
	uid, gid, err := lookupIDs(m.Owner, m.Group)
	if err != nil {
		return err
	}
	if err := e.refuseGiveDir(d, uid, gid); err != nil {
		return err
	}
	if err := refuseLockedFile(d); err != nil {
		return err
	}
	if keep, err := e.keepsACLs(d, uid); err != nil {
		return err
	} else if !keep {
		if err := ownWithACL(d, uid, nil); err != nil {
			return err
		}
	}
	return applyMeta(d, m)
}

// refuseGiveDir is an error when d, the directory at the entry, is not empty,
// uid may not read it, and someone besides root could have moved it there.
func (e *entry) refuseGiveDir(d *os.File, uid, gid int) error {
	if e.movable == "" {
		return nil
	}
	var st unix.Stat_t
	if err := unix.Fstat(int(d.Fd()), &st); err != nil {
		return &fs.PathError{Op: "fstat", Path: e.path, Err: err}
	}
	denied, err := aclDeniesRead(d)
	if err != nil {
		return err
	}
	if int(st.Uid) == uid || !denied && mayRead(st, uid, accountGroups(uid, gid)) {
		return nil
	}
	empty, err := isEmpty(d)
	if err != nil || empty {
		return err
	}
	return fmt.Errorf("%s is %s's, not empty, and %s may not read it: tend does not give it to them, since someone could have moved it there (%s); remove it, or change its owner by hand",
		e.path, userName(st.Uid), userName(uint32(uid)), e.movable)
}

// isEmpty reports whether the directory d, not read from yet, has no
// entries, and rewinds it.
func isEmpty(d *os.File) (bool, error) {
	_, err := d.Readdirnames(1)
	if _, serr := d.Seek(0, io.SeekStart); serr != nil {
		return false, serr
	}
	if err == io.EOF {
		return true, nil
	}
	return false, err
}

// Update leaves what the lifecycle ignores as the directory has it.
func (i dirImpl) Update(c *resource.Ctx, s *DirectorySpec, _ dirObserved, _ placed) error {
	if s.Absent {
		_, err := s.clear(c)
		return err
	}
	live, exists, err := i.Read(c, s)
	if err != nil {
		return err
	}
	if !exists {
		return fmt.Errorf("%s does not exist", s.Path)
	}
	w := *s
	m := s.meta().keep(c, live.meta)
	w.Mode, w.Owner, w.Group = m.Mode, m.Owner, m.Group
	if s.Attributes != nil && ignored(c, "attributes") {
		w.Attributes = live.Attributes
	}
	w.PurgeUnmanaged = s.PurgeUnmanaged && !ignored(c, "unmanaged")
	_, err = convergeDir(c, &w)
	return err
}

// convergeDir gives the directory its metadata and attributes, and purges
// it. It returns where it found it.
func convergeDir(c *resource.Ctx, s *DirectorySpec) (placed, error) {
	e, err := walkTo(s.Path)
	if err != nil {
		return placed{}, err
	}
	defer e.Close()
	d, err := e.openAsDir()
	if err != nil {
		return placed{}, err
	}
	defer d.Close()
	return e.placed(), withAttributes(d, s.Attributes, func() error {
		if err := e.applyDirMeta(d, s.meta()); err != nil {
			return err
		}
		if !s.PurgeUnmanaged {
			return nil
		}
		names, err := unmanaged(c, d, s.Path, s.PurgeExclude)
		if err != nil {
			return err
		}
		for _, n := range names {
			c.Logf("purge %s", filepath.Join(s.Path, n))
			if err := e.in(d, n).removeAll(); err != nil {
				return err
			}
		}
		return nil
	})
}

// Delete has nothing to delete when absent.
func (dirImpl) Delete(c *resource.Ctx, s *DirectorySpec, d placed) error {
	if s.Absent {
		return nil
	}
	if s.Path == "/" {
		return fmt.Errorf("tend does not delete /: forget it (on_remove = \"forget\")")
	}
	name := d.name(s.Path)
	if leftToAnother(c, name) {
		return nil
	}
	e, err := d.reach(c, s.Path, "directory", os.FileMode.IsDir)
	if err != nil || e == nil {
		return err
	}
	defer e.Close()
	return e.removeUnlocked(s.Attributes != nil, func() error { return removeTreeKeeping(c, e, name) })
}

// removeTreeKeeping removes e, which the config names path, with everything
// in it, except what resources in the config manage and the directories that
// hold it, such as a directory moved into its own old path: those stay,
// unmanaged, as the parents a directory creates do.
func removeTreeKeeping(c *resource.Ctx, e *entry, path string) error {
	fi, err := e.lstat()
	if err != nil || fi == nil {
		return err
	}
	if !fi.IsDir() || !stayingUnder(c, path) {
		return e.removeAll()
	}
	return clearKeeping(c, e, path)
}

// clearKeeping is removeTreeKeeping for everything in the directory e, but not
// e itself.
func clearKeeping(c *resource.Ctx, e *entry, path string) error {
	return e.clear(func(e *entry, name string) error {
		p := filepath.Join(path, name)
		if staying(c, p) {
			c.Logf("keeping %s: %s needs it", path, p)
			return nil
		}
		return removeTreeKeeping(c, e, p)
	})
}

// clear calls remove with every entry of the directory e and its name, in
// order.
func (e *entry) clear(remove func(e *entry, name string) error) error {
	d, err := e.openAsDir()
	if err != nil {
		return err
	}
	defer d.Close()
	names, err := d.Readdirnames(-1)
	if err != nil {
		return err
	}
	sort.Strings(names)
	for _, n := range names {
		if err := remove(e.in(d, n), n); err != nil {
			return err
		}
	}
	return nil
}
