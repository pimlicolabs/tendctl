package resources

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/pimlicolabs/tendctl/pkg/resource"
)

// extractNew extracts the archive into s.Path, which does not exist: into a
// scratch directory beside it first, renamed into place once complete, so
// a failure leaves nothing at s.Path.
func extractNew(c *resource.Ctx, s *ArchiveSpec) error {
	c.Logf("extract %s into %s", s.Source, s.Path)
	scratch := filepath.Join(filepath.Dir(s.Path), "."+filepath.Base(s.Path)+scratchName)
	if err := removeTree(scratch); err != nil {
		return err
	}
	if err := os.Mkdir(scratch, 0o700); err != nil {
		return err
	}
	err := func() error {
		root, err := os.OpenRoot(scratch)
		if err != nil {
			return err
		}
		defer root.Close()
		m, err := extract(s, root)
		if err != nil {
			return err
		}
		if err := writeManifest(c, s.Path, m); err != nil {
			return err
		}
		if err := os.Rename(scratch, s.Path); err != nil {
			removeManifest(c, s.Path)
			return err
		}
		return nil
	}()
	if err != nil {
		os.RemoveAll(scratch)
	}
	return err
}

// installer puts a new extraction in place in a directory that exists. It
// reaches the directory's entries through a tree, so it follows no link put
// in place of one of the archive's directories, and logs what it changes
// so a failure can put it back.
type installer struct {
	c *resource.Ctx
	t *tree
	// scratch holds the new extraction.
	scratch *os.Root
	// backup, when set, receives what is in the way and was not extracted
	// by tend before: the originals of an adopted directory.
	backup string
	// aside is asideName opened, through which entries leave the tree for
	// the backup and come back.
	aside *os.File
	n     int
	// undo holds what puts back each change, in the order made.
	undo []func() error
	// dirs are directories whose owner, group and mode are set last,
	// deepest first, once their entries are in.
	dirs []extracted
	// backupDirs are directories made in the backup, whose recorded
	// metadata is set last for the same reason.
	backupDirs []extracted
	// placed maps a file of the new extraction, by inode, to its entry,
	// once placed: the archive's hard links to it become links to it.
	placed map[uint64]*extracted
}

// install extracts the archive into s.Path, which exists, in place. old is
// the manifest of the last extraction, or nil. Entries of old that the new
// archive lacks are deleted, directories only when empty; entries already
// there as the new archive has them stay as they are; what is in the way of
// the others and is not in old goes into backup when it is set and lacks
// it, so removal can put it back, unless it is under a directory the
// archive put where an original file was (see original). Anything else in
// the way is replaced, and what is not is left alone. The archive
// is extracted into a scratch directory first, so a bad archive changes
// nothing, and a failure while entries move into place puts back
// everything moved, so the directory is as it was.
func install(c *resource.Ctx, s *ArchiveSpec, old *archiveManifest, backup string) (err error) {
	c.Logf("extract %s into %s", s.Source, s.Path)
	t, err := openTree(s.Path)
	if err != nil {
		return err
	}
	defer t.Close()
	// Left by an interrupted run.
	for _, n := range []string{scratchName, asideName} {
		if err := t.removeAll(n); err != nil {
			return err
		}
	}
	defer t.removeAll(scratchName)
	defer t.removeAll(asideName)
	if err := t.mkdir(scratchName, 0o700); err != nil {
		return err
	}
	scratch, err := t.openRoot(scratchName)
	if err != nil {
		return err
	}
	defer scratch.Close()
	m, err := extract(s, scratch)
	if err != nil {
		return err
	}

	if err := t.mkdir(asideName, 0o700); err != nil {
		return err
	}
	aside, err := t.openDir(asideName)
	if err != nil {
		return t.fail(err, asideName)
	}
	defer aside.Close()
	in := &installer{c: c, t: t, scratch: scratch, backup: backup, aside: aside, placed: map[uint64]*extracted{}}
	defer func() {
		if err == nil {
			return
		}
		for _, undo := range slices.Backward(in.undo) {
			if uerr := undo(); uerr != nil {
				err = fmt.Errorf("%w; and putting back what it changed: %w", err, uerr)
				return
			}
		}
	}()
	if err := in.apply(old, m); err != nil {
		return err
	}
	return writeManifest(c, s.Path, m)
}

// apply deletes old entries the new manifest m lacks and puts m's entries
// in place. A file of m gets the modification time it has in the tree.
func (in *installer) apply(old, m *archiveManifest) error {
	fresh := map[string]bool{}
	for _, e := range m.Entries {
		fresh[e.Path] = true
	}
	was := map[string]*extracted{}
	if old != nil {
		for i, e := range old.Entries {
			was[e.Path] = &old.Entries[i]
		}
		// Old entries the new archive lacks, children first. One under
		// something that is no longer a directory is not reached: it is
		// no longer there to delete.
		for _, e := range slices.Backward(old.Entries) {
			if e.Path == "." || fresh[e.Path] || in.others(e.Path) {
				continue
			}
			fi, err := in.t.lstat(e.Path)
			if err != nil {
				return err
			}
			switch {
			case fi == nil:
			case fi.IsDir() && e.Type == "dir":
				if err := in.removeDir(e.Path, fi); err != nil {
					return err
				}
			case !fi.IsDir() && e.Type != "dir":
				if _, err := in.setAside(e.Path); err != nil {
					return err
				}
			}
		}
	}

	// New entries, parents first.
	for i := range m.Entries {
		e := &m.Entries[i]
		if e.Path == "." {
			continue
		}
		managed := in.c.Managed[in.t.path(e.Path)]
		if !managed && in.others(e.Path) {
			continue
		}
		fi, err := in.t.lstat(e.Path)
		if err != nil {
			return err
		}
		switch {
		case fi == nil:
			err = in.place(e, nil)
		case managed:
			// Another resource's: written only where nothing is.
		case fi.IsDir() && e.Type == "dir":
			if was[e.Path] == nil && in.original(e.Path) {
				err = in.backupDir(e.Path, fi)
			}
			in.dirs = append(in.dirs, *e)
		case was[e.Path] == nil && in.original(e.Path) && !in.backedUp(e.Path):
			// An original, which removal puts back.
			err = in.place(e, func() error { return in.toBackup(e.Path) })
		default:
			var same bool
			if same, err = in.same(e, fi, was[e.Path]); err == nil && !same {
				err = in.place(e, func() error {
					_, err := in.setAside(e.Path)
					return err
				})
			}
		}
		if err != nil {
			return err
		}
	}

	for _, e := range slices.Backward(in.dirs) {
		if err := in.setMeta(e); err != nil {
			return err
		}
	}
	for _, e := range slices.Backward(in.backupDirs) {
		p := filepath.Join(in.backup, e.Path)
		if err := os.Lchown(p, e.UID, e.GID); err != nil {
			return err
		}
		if err := os.Chmod(p, fileMode(e.Mode)); err != nil {
			return err
		}
	}
	return in.setMeta(m.Entries[0])
}

// others reports whether the entry rel is another resource's.
func (in *installer) others(rel string) bool {
	return others(in.c, in.t.dir, rel, in.t.lstat)
}

// same reports whether what is at e's path, which fi describes, is e
// already, so it stays as it is: an upgrade or a repair replaces only what
// differs, and what it does not replace keeps its label, its ACLs and its
// inode. prev is the entry the last extraction made there, or nil. A file
// still as tend wrote prev (its size and mtime) has prev's content, known
// without hashing; any other is hashed. A file's mtime in the tree goes
// into e.
func (in *installer) same(e *extracted, fi fs.FileInfo, prev *extracted) (bool, error) {
	want, quick := *e, false
	if prev != nil && prev.Type == "file" && fi.Mode().IsRegular() &&
		fi.Size() == prev.Size && fi.ModTime().UnixNano() == prev.MTime {
		if prev.SHA256 != e.SHA256 {
			return false, nil
		}
		want.MTime, quick = prev.MTime, true
	}
	var kinds []string
	err := in.t.at(e.Path, func(p string) (err error) {
		kinds, err = differences(want, p, fi, quick)
		return err
	})
	if err != nil || len(kinds) > 0 {
		return false, in.t.fail(err, e.Path)
	}
	if e.Type == "file" {
		e.MTime = fi.ModTime().UnixNano()
	}
	return true, nil
}

// place puts the new entry e at its path, once clear, when set, has moved
// what is there out of the way. A directory is made there, its metadata
// set last. A file or a link is made beside its path first, in the same
// directory, so it gets what that directory gives a new entry, as tar
// extracting there gives it: its SELinux type, its default ACL. It is then
// renamed into place, which replaces a running program without writing it.
func (in *installer) place(e *extracted, clear func() error) error {
	if placeHook != nil {
		if err := placeHook(e.Path); err != nil {
			return err
		}
	}
	if e.Type == "dir" {
		if clear != nil {
			if err := clear(); err != nil {
				return err
			}
		}
		if err := in.t.mkdir(e.Path, 0o700); err != nil {
			return err
		}
		in.undo = append(in.undo, func() error { return in.t.remove(e.Path) })
		in.dirs = append(in.dirs, *e)
		return in.t.lchown(e.Path, e.UID, e.GID)
	}
	d, name, err := in.t.parent(e.Path)
	if err != nil {
		return in.t.fail(err, e.Path)
	}
	defer d.Close()
	tmp := fdPath(d, tempName())
	err = in.make(e, tmp)
	if err == nil && clear != nil {
		err = clear()
	}
	if err == nil {
		err = in.t.fail(os.Rename(tmp, fdPath(d, name)), e.Path)
	}
	if err != nil {
		os.Remove(tmp)
		return err
	}
	in.undo = append(in.undo, func() error { return in.t.remove(e.Path) })
	return nil
}

// make makes the file or link e at tmp, a path beside e's own: a link with
// its target and owner; a file with the content, owner, mode and
// modification time it has in the scratch directory, or, when it is a hard
// link of a file placed already, as a link to that file.
func (in *installer) make(e *extracted, tmp string) error {
	if e.Type == "symlink" {
		if err := os.Symlink(e.Target, tmp); err != nil {
			return in.t.fail(err, e.Path)
		}
		return in.t.fail(os.Lchown(tmp, e.UID, e.GID), e.Path)
	}
	src, err := in.scratch.Open(e.Path)
	if err != nil {
		return err
	}
	defer src.Close()
	sfi, err := src.Stat()
	if err != nil {
		return err
	}
	ino := statOf(sfi).Ino
	if first := in.placed[ino]; first != nil {
		e.MTime = first.MTime
		return in.t.fail(in.t.at(first.Path, func(p string) error { return os.Link(p, tmp) }), e.Path)
	}
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return in.t.fail(err, e.Path)
	}
	defer f.Close()
	err = func() error {
		if _, err := io.Copy(f, src); err != nil {
			return err
		}
		// chown clears setuid and setgid: the mode comes after it.
		if err := f.Chown(e.UID, e.GID); err != nil {
			return err
		}
		if err := f.Chmod(fileMode(e.Mode)); err != nil {
			return err
		}
		// Through the open file, whatever is at tmp by now.
		if err := os.Chtimes(fdDir(f), time.Time{}, sfi.ModTime()); err != nil {
			return err
		}
		fi, err := f.Stat()
		if err != nil {
			return err
		}
		e.MTime = fi.ModTime().UnixNano()
		return f.Close()
	}()
	if err != nil {
		return in.t.fail(err, e.Path)
	}
	in.placed[ino] = e
	return nil
}

// placeHook, set by tests, runs before each entry is placed; an error fails
// the install there.
var placeHook func(rel string) error

// setMeta gives a directory, made or kept, the manifest's owner, group and
// mode where it has others, and logs what it had.
func (in *installer) setMeta(e extracted) error {
	uid, gid, mode, err := in.t.dirMeta(e.Path)
	if err != nil {
		return err
	}
	want := fileMode(e.Mode)
	if uid == e.UID && gid == e.GID && mode == want {
		return nil
	}
	in.undo = append(in.undo, func() error { return in.t.setDirMeta(e.Path, uid, gid, mode) })
	return in.t.setDirMeta(e.Path, e.UID, e.GID, want)
}

// setAside moves what is at rel into asideName, under a name of its own,
// and returns that name.
func (in *installer) setAside(rel string) (string, error) {
	in.n++
	name := strconv.Itoa(in.n)
	to := path.Join(asideName, name)
	if err := in.t.rename(rel, to); err != nil {
		return "", err
	}
	in.undo = append(in.undo, func() error { return in.t.rename(to, rel) })
	return name, nil
}

// removeDir removes an old directory if it is empty: one that holds what
// someone else put there stays.
func (in *installer) removeDir(rel string, fi fs.FileInfo) error {
	err := in.t.remove(rel)
	if notEmpty(err) {
		return nil
	}
	if err != nil {
		return err
	}
	st := statOf(fi)
	uid, gid, mode := int(st.Uid), int(st.Gid), fi.Mode()&permBits
	in.undo = append(in.undo, func() error {
		if err := in.t.mkdir(rel, 0o700); err != nil {
			return err
		}
		return in.t.setDirMeta(rel, uid, gid, mode)
	})
	return nil
}

// original reports whether what is at rel, which the last extraction did
// not make, may be an original, there before the archive was adopted, which
// removal puts back: the archive is adopted, and the backup holds no file
// or link above rel. A file or link there is an original the archive
// replaced with one of its directories: what is under that directory came
// later, and removal puts the file or link back in the directory's place.
func (in *installer) original(rel string) bool {
	if in.backup == "" {
		return false
	}
	for p := path.Dir(rel); p != "."; p = path.Dir(p) {
		if fi, err := os.Lstat(filepath.Join(in.backup, p)); err == nil && !fi.IsDir() {
			return false
		}
	}
	return true
}

// backedUp reports whether the backup holds something at rel already: an
// original recorded by an earlier extraction.
func (in *installer) backedUp(rel string) bool {
	_, err := os.Lstat(filepath.Join(in.backup, rel))
	return err == nil
}

// backupDir records the original directory at rel, which an extracted
// directory meets, as a directory in the backup with its owner, group and
// mode, unless the backup has it.
func (in *installer) backupDir(rel string, fi fs.FileInfo) error {
	if in.backedUp(rel) {
		return nil
	}
	if err := in.backupParents(rel); err != nil {
		return err
	}
	p := filepath.Join(in.backup, rel)
	if err := os.Mkdir(p, 0o700); err != nil {
		return err
	}
	in.undo = append(in.undo, func() error { return os.Remove(p) })
	st := statOf(fi)
	in.backupDirs = append(in.backupDirs, extracted{Path: rel, UID: int(st.Uid), GID: int(st.Gid), Mode: modeString(fi.Mode())})
	return nil
}

// backupParents makes the directories above rel in the backup that it
// lacks, recording the tree's directories there.
func (in *installer) backupParents(rel string) error {
	dir := path.Dir(rel)
	if dir == "." || in.backedUp(dir) {
		return nil
	}
	fi, err := in.t.lstat(dir)
	if err != nil {
		return err
	}
	if fi == nil || !fi.IsDir() {
		return in.t.fail(errNotReached, rel)
	}
	return in.backupDir(dir, fi)
}

// toBackup moves what is at rel into the backup, at rel: within the tree
// into asideName first, then out through the open aside directory, copied
// with its metadata when the backup is on another filesystem.
func (in *installer) toBackup(rel string) error {
	name, err := in.setAside(rel)
	if err != nil {
		return err
	}
	if err := in.backupParents(rel); err != nil {
		return err
	}
	src, dst := fdPath(in.aside, name), filepath.Join(in.backup, rel)
	if err := move(src, dst); err != nil {
		return fmt.Errorf("back up %s: %w", in.t.path(rel), err)
	}
	in.undo = append(in.undo, func() error { return move(dst, src) })
	return nil
}

// fdPath names the entry name of the open directory d without the
// directory's path: /proc/self/fd/<n>/<name>.
func fdPath(d *os.File, name string) string { return fdDir(d) + "/" + name }

// statOf is the stat structure behind fi.
func statOf(fi fs.FileInfo) *syscall.Stat_t { return fi.Sys().(*syscall.Stat_t) }

// restoreArchive removes an archive extracted into a directory that was
// there: deletes the entries tend extracted, keeping what others manage and
// directories that hold what someone else put there, then puts back the
// backup and the directory's own metadata. Entries under something that is
// no longer a directory are not reached, so not deleted. When an original
// cannot go back, because a directory the archive put in its place holds
// what someone else put there, it fails first and changes nothing. Run
// again after a failure, it finishes the job: the manifest goes once the
// entries are deleted, and the backup once it is back.
func restoreArchive(c *resource.Ctx, s *ArchiveSpec, d archiveData) error {
	fi, err := lstat(s.Path)
	if err != nil {
		return err
	}
	if fi == nil || !fi.IsDir() {
		// Nothing left to restore into.
		if d.Backup != "" {
			if err := removeTree(d.Backup); err != nil {
				return err
			}
		}
		return removeManifest(c, s.Path)
	}
	t, err := openTree(s.Path)
	if err != nil {
		return err
	}
	defer t.Close()
	m, err := readManifest(c, s.Path)
	if err != nil {
		return err
	}
	if m != nil {
		if d.Backup != "" {
			if err := checkPutBack(c, t, m, d.Backup); err != nil {
				return err
			}
		}
		for _, e := range slices.Backward(m.Entries) {
			if e.Path == "." || others(c, s.Path, e.Path, t.lstat) {
				continue
			}
			// An original directory the backup records stays: its
			// metadata is put back below, with its label and xattrs.
			if d.Backup != "" {
				if b, err := os.Lstat(filepath.Join(d.Backup, e.Path)); err == nil && b.IsDir() {
					continue
				}
			}
			err := t.remove(e.Path)
			if errors.Is(err, errNotReached) || errors.Is(err, fs.ErrNotExist) || notEmpty(err) {
				continue
			}
			if err != nil {
				return err
			}
		}
		if err := removeManifest(c, s.Path); err != nil {
			return err
		}
	}
	if d.Backup != "" {
		if err := putBack(t, d.Backup); err != nil {
			return err
		}
	}
	if d.Original != nil {
		if err := applyMeta(s.Path, *d.Original); err != nil {
			return err
		}
	}
	if d.Backup != "" {
		return removeTree(d.Backup)
	}
	return nil
}

// checkPutBack fails before the removal of an adopted archive changes
// anything when an original file or link could not go back: the archive
// put a directory in its place, and that directory holds something the
// removal does not delete, such as what the software wrote there.
func checkPutBack(c *resource.Ctx, t *tree, m *archiveManifest, backup string) error {
	deleted := map[string]bool{}
	for _, e := range m.Entries {
		if e.Path != "." && !others(c, t.dir, e.Path, t.lstat) {
			deleted[e.Path] = true
		}
	}
	return filepath.WalkDir(backup, func(p string, de fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(backup, p)
		if err != nil || rel == "." {
			return err
		}
		fi, err := t.lstat(rel)
		switch {
		case err != nil:
			return err
		case de.IsDir() && fi != nil && fi.IsDir():
			return nil
		case de.IsDir():
			return filepath.SkipDir
		case fi != nil && fi.IsDir():
			stray, err := strayIn(t, rel, deleted)
			if err != nil {
				return err
			}
			if stray != "" {
				return cannotPutBack(t, rel, stray)
			}
		}
		return nil
	})
}

// strayIn returns the first entry under the directory rel of t, in name
// order, that deleted lacks, or "" when there is none.
func strayIn(t *tree, rel string, deleted map[string]bool) (string, error) {
	d, err := t.openDir(rel)
	if errors.Is(err, errNotReached) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	names, err := d.Readdirnames(-1)
	d.Close()
	if err != nil {
		return "", t.fail(err, rel)
	}
	slices.Sort(names)
	for _, name := range names {
		r := path.Join(rel, name)
		if !deleted[r] {
			return r, nil
		}
		fi, err := t.lstat(r)
		if err != nil {
			return "", err
		}
		if fi != nil && fi.IsDir() {
			if stray, err := strayIn(t, r, deleted); err != nil || stray != "" {
				return stray, err
			}
		}
	}
	return "", nil
}

// cannotPutBack says that the original at rel cannot go back because of
// stray, in the directory the archive put there.
func cannotPutBack(t *tree, rel, stray string) error {
	return fmt.Errorf("cannot restore %s: the archive's directory there holds %s, which it did not extract: move that away first; set lifecycle { on_remove = \"forget\" } to remove the resource without restoring it",
		t.path(rel), t.path(stray))
}

// putBack moves the backup's entries into the tree, parents first: what
// the tree lacks moves back whole, and a directory both have gets the
// recorded metadata. A file or link in the way is replaced, and an empty
// directory in the way removed; one that holds anything fails it, as
// checkPutBack does.
func putBack(t *tree, backup string) error {
	if fi, err := lstat(backup); err != nil || fi == nil {
		return err
	}
	if err := t.removeAll(asideName); err != nil {
		return err
	}
	if err := t.mkdir(asideName, 0o700); err != nil {
		return err
	}
	defer t.removeAll(asideName)
	aside, err := t.openDir(asideName)
	if err != nil {
		return t.fail(err, asideName)
	}
	defer aside.Close()
	var dirs []extracted
	n := 0
	err = filepath.WalkDir(backup, func(p string, de fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(backup, p)
		if err != nil || rel == "." {
			return err
		}
		fi, err := t.lstat(rel)
		if err != nil {
			return err
		}
		if fi != nil && fi.IsDir() && de.IsDir() {
			b, err := de.Info()
			if err != nil {
				return err
			}
			st := statOf(b)
			dirs = append(dirs, extracted{Path: rel, UID: int(st.Uid), GID: int(st.Gid), Mode: modeString(b.Mode())})
			return nil
		}
		switch {
		case fi != nil && fi.IsDir():
			err := t.remove(rel)
			if notEmpty(err) {
				stray, serr := strayIn(t, rel, nil)
				if serr != nil {
					return serr
				}
				return cannotPutBack(t, rel, stray)
			}
			if err != nil {
				return err
			}
		case fi != nil:
			if err := t.remove(rel); err != nil {
				return err
			}
		}
		n++
		name := strconv.Itoa(n)
		if err := move(p, fdPath(aside, name)); err != nil {
			return fmt.Errorf("restore %s: %w", t.path(rel), err)
		}
		if err := t.rename(path.Join(asideName, name), rel); err != nil {
			return err
		}
		if de.IsDir() {
			return filepath.SkipDir
		}
		return nil
	})
	if err != nil {
		return err
	}
	for _, e := range slices.Backward(dirs) {
		if err := t.setDirMeta(e.Path, e.UID, e.GID, fileMode(e.Mode)); err != nil {
			return err
		}
	}
	return nil
}

// removeOwned deletes dir, which tend extracted, with everything in it,
// except what resources that stay in the config manage under it and the
// directories on the way there: the path the archive moves to, when it is
// inside the old one, or another archive extracted into one of its
// directories. What records leaving the config manage there goes with it,
// whichever of them is removed first. A directory kept on the way to a
// path that is gone by then is removed too.
func removeOwned(c *resource.Ctx, dir string) error {
	if !stayingUnder(c, dir) {
		return removeTree(dir)
	}
	if fi, err := lstat(dir); err != nil || fi == nil {
		return err
	}
	t, err := openTree(dir)
	if err != nil {
		return err
	}
	defer t.Close()
	if err := removeExcept(c, t, "."); err != nil {
		return err
	}
	if err := os.Remove(dir); !notEmpty(err) {
		return err
	}
	return nil
}

// removeExcept removes what is in the directory rel of t, except what
// resources that stay in the config manage and the directories that lead
// to it, which are removed only if nothing is left in them.
func removeExcept(c *resource.Ctx, t *tree, rel string) error {
	d, err := t.openDir(rel)
	if errors.Is(err, errNotReached) {
		return nil
	}
	if err != nil {
		return err
	}
	names, err := d.Readdirnames(-1)
	d.Close()
	if err != nil {
		return t.fail(err, rel)
	}
	for _, name := range names {
		r := path.Join(rel, name)
		full := t.path(r)
		if staying(c, full) {
			continue
		}
		if fi, err := t.lstat(r); err == nil && fi != nil && fi.IsDir() && stayingUnder(c, full) {
			if err := removeExcept(c, t, r); err != nil {
				return err
			}
			if err := t.remove(r); err != nil && !notEmpty(err) {
				return err
			}
			continue
		}
		if err := t.removeAll(r); err != nil {
			return err
		}
	}
	return nil
}

// notEmpty reports whether err is that of removing a directory that is not
// empty.
func notEmpty(err error) bool {
	return errors.Is(err, syscall.ENOTEMPTY) || errors.Is(err, syscall.EEXIST)
}

// staying reports whether a resource that stays in the config manages p.
func staying(c *resource.Ctx, p string) bool { return c.Managed[p] && !c.Leaving[p] }

// stayingUnder reports whether a resource that stays in the config manages
// a path under dir.
func stayingUnder(c *resource.Ctx, dir string) bool {
	for p := range c.Managed {
		if strings.HasPrefix(p, dir+"/") && !c.Leaving[p] {
			return true
		}
	}
	return false
}
