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
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"github.com/pimlicolabs/tendctl/pkg/resource"
)

// extractNew extracts the archive into s.Path, which does not exist: into a
// scratch directory beside it first, renamed into place once complete, so
// a failure leaves nothing at s.Path. An entry whose path a symlink resource
// has, or one keeps absent, is left out. It returns where it put it.
func extractNew(c *resource.Ctx, s *ArchiveSpec) (placed, error) {
	c.Logf("extract %s into %s", s.Source, s.Path)
	e, err := walkTo(s.Path)
	if err != nil {
		return placed{}, err
	}
	defer e.Close()
	scratch := e.beside("." + e.name + scratchName)
	if err := scratch.removeAll(); err != nil {
		return placed{}, err
	}
	d, err := scratch.mkdir(0o700)
	if err != nil {
		return placed{}, err
	}
	defer d.Close()
	err = func() error {
		root, err := rootOf(d, scratch.path)
		if err != nil {
			return err
		}
		defer root.Close()
		m, err := extract(s, root)
		if err != nil {
			return err
		}
		for _, e := range m.Entries {
			if p := filepath.Join(s.Path, e.Path); isLink(c, p) || c.Absent[p] {
				if err := root.RemoveAll(e.Path); err != nil {
					return err
				}
			}
		}
		if err := writeManifest(c, e.path, m); err != nil {
			return err
		}
		if err := chownDir(d, m.Entries[0].UID, m.Entries[0].GID, fileMode(m.Entries[0].Mode)); err != nil {
			return err
		}
		if err := e.rename(scratch.at()); err != nil {
			removeManifest(c, e.path)
			return err
		}
		return nil
	}()
	if err != nil {
		scratch.removeAll()
	}
	return e.placed(), err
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
	// keep leaves what was done by hand to the last extraction's entries.
	keep bool
	// n counts what is in asideName.
	n int
	// undo holds what puts back each change, in the order made.
	undo []func() error
	// dirs are directories whose owner, group and mode are set last,
	// deepest first, once their entries are in.
	dirs []extracted
	// placed maps a file of the new extraction, by inode, to its entry,
	// once placed: the archive's hard links to it become links to it.
	placed map[uint64]*extracted
}

// install extracts the archive into s.Path, which exists, in place. old is
// the manifest of the last extraction, or nil. Entries of old that the new
// archive lacks are deleted, directories only when empty; entries already
// there as the new archive has them stay as they are, and a file or link in
// the way of the others is replaced. A directory in the way of a file or a
// link fails it, unless an extraction made it and nothing else is in it:
// nobody said that what it holds may go. What is not in the way is left
// alone. The archive is extracted into a scratch directory first, so a bad
// archive changes nothing, and a failure while entries move into place puts
// back everything moved, so the directory is as it was. It returns where that
// is.
//
// keep leaves what was done by hand to old's entries as it is: one that was
// deleted or replaced by something of another type is not put back, and of any
// other the content, link target, owner, group or mode that was changed stays,
// while the rest becomes the new archive's. What tend itself removed there in
// this run (takenBack) is put back all the same. The manifest has what the
// archive says, so what stays still shows as changed.
func install(c *resource.Ctx, s *ArchiveSpec, old *archiveManifest, keep bool) (at placed, err error) {
	c.Logf("extract %s into %s", s.Source, s.Path)
	e, err := walkTo(s.Path)
	if err != nil {
		return placed{}, err
	}
	defer e.Close()
	at = e.placed()
	t, err := e.tree(s.Path)
	if err != nil {
		return at, err
	}
	defer t.Close()
	// Left by an interrupted run.
	for _, n := range []string{scratchName, asideName} {
		if err := t.removeAll(n); err != nil {
			return at, err
		}
	}
	defer t.removeAll(scratchName)
	defer t.removeAll(asideName)
	d, err := t.mkdir(scratchName)
	if err != nil {
		return at, err
	}
	defer d.Close()
	scratch, err := rootOf(d, filepath.Join(t.real, scratchName))
	if err != nil {
		return at, err
	}
	defer scratch.Close()
	m, err := extract(s, scratch)
	if err != nil {
		return at, err
	}

	aside, err := t.mkdir(asideName)
	if err != nil {
		return at, err
	}
	aside.Close()
	in := &installer{c: c, t: t, scratch: scratch, keep: keep, placed: map[uint64]*extracted{}}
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
		return at, err
	}
	return at, writeManifest(c, e.path, m)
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
			if fi != nil && in.keep {
				if kinds, err := in.byHand(e, fi); err != nil {
					return err
				} else if len(kinds) > 0 {
					continue
				}
			}
			switch {
			case fi == nil, e.Found:
			case fi.IsDir() && e.Type == "dir":
				if err := in.removeDir(e.Path, fi); err != nil {
					return err
				}
			case !fi.IsDir() && e.Type != "dir":
				if err := in.setAside(e.Path); err != nil {
					return err
				}
			}
		}
	}

	// New entries, parents first. e is what is to be there: the manifest's
	// entry, but for what keep leaves.
	top, back := m.Entries[0], *takenBack(in.c, in.t.dir)
	for i := range m.Entries {
		entry := &m.Entries[i]
		kept := *entry
		e := &kept
		fi, err := in.t.lstat(e.Path)
		if err != nil {
			return err
		}
		prev := was[e.Path]
		// found: a directory that no extraction made.
		found := e.Path != "." && fi != nil && fi.IsDir() && (prev == nil || prev.Found)
		entry.Found = found && e.Type == "dir"
		// A symlink resource would refuse an entry at its path, and an absent
		// one would delete it.
		if isLink(in.c, in.t.path(e.Path)) || in.c.Absent[in.t.path(e.Path)] || underOthers(in.c, in.t.dir, e.Path, in.t.lstat) {
			continue
		}
		managed := e.Path != "." && in.c.Managed[in.t.path(e.Path)]
		if in.keep && prev != nil && !managed && !back[e.Path] {
			if fi == nil {
				continue
			}
			kinds, err := in.byHand(*prev, fi)
			if err != nil {
				return err
			}
			if len(kinds) > 0 && (kinds[0] == "type" || e.Type != prev.Type) {
				continue
			}
			if err := in.keepByHand(e, fi, kinds); err != nil {
				return err
			}
		}
		if e.Path == "." {
			top = *e
			continue
		}
		switch {
		case fi == nil && in.keep && !in.reached(e.Path):
			// Under a directory that was deleted or replaced by hand.
		case fi == nil:
			err = in.place(e, false)
		case managed:
			// Another resource's: written only where nothing is.
		case fi.IsDir() && e.Type == "dir":
			in.dirs = append(in.dirs, *e)
		case fi.IsDir():
			// What the old archive had in it is gone by now.
			if !found {
				if err := in.removeDir(e.Path, fi); err != nil {
					return err
				}
				if fi, err = in.t.lstat(e.Path); err != nil {
					return err
				}
			}
			if fi != nil {
				return fmt.Errorf("%s is a directory with what tend did not extract, and the archive has a %s there: move it away first", in.t.path(e.Path), e.Type)
			}
			err = in.place(e, false)
		case e.edited:
			if st := statOf(fi); int(st.Uid) != e.UID || int(st.Gid) != e.GID || modeString(fi.Mode()) != e.Mode {
				err = in.place(e, true)
			}
		default:
			var same bool
			if same, err = in.same(e, fi, prev); err == nil && !same {
				err = in.place(e, true)
			}
		}
		if err != nil {
			return err
		}
		if !e.edited { // else the edit would pass for the archive's content
			entry.MTime = e.MTime
		}
	}

	for _, e := range slices.Backward(in.dirs) {
		if err := in.setMeta(e); err != nil {
			return err
		}
	}
	return in.setMeta(top)
}

// byHand names what was done by hand to e, an entry of the last extraction,
// which fi describes now, as differences does.
func (in *installer) byHand(e extracted, fi fs.FileInfo) (kinds []string, err error) {
	err = in.t.at(e.Path, func(p string) (err error) {
		kinds, err = differences(e, p, fi, true)
		return err
	})
	return kinds, in.t.fail(err, e.Path)
}

// keepByHand gives e, the new entry, what was done by hand to the one there,
// which fi describes: kinds, as byHand names it. Setuid and setgid bits of a
// file whose mode or content its owner may have chosen do not stay on one that
// gets another owner or group, as chown clears them: they would let that user
// act as the new one.
func (in *installer) keepByHand(e *extracted, fi fs.FileInfo, kinds []string) (err error) {
	st := statOf(fi)
	theirs := false
	for _, k := range kinds {
		switch k {
		case "mode":
			e.Mode, theirs = modeString(fi.Mode()), true
		case "owner":
			e.UID = int(st.Uid)
		case "group":
			e.GID = int(st.Gid)
		case "content":
			e.edited, theirs = true, true
		case "target":
			err = in.t.at(e.Path, func(p string) (err error) {
				e.Target, err = os.Readlink(p)
				return err
			})
		}
	}
	if e.Type == "file" && theirs && st.Uid != 0 && (int(st.Uid) != e.UID || int(st.Gid) != e.GID) {
		e.Mode = modeString(fileMode(e.Mode) &^ (fs.ModeSetuid | fs.ModeSetgid))
	}
	return in.t.fail(err, e.Path)
}

// reached reports whether the directory of rel is there.
func (in *installer) reached(rel string) bool {
	d, _, err := in.t.parent(rel)
	if err == nil {
		d.Close()
	}
	return err == nil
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

// place puts the new entry e at its path, setting aside what is there when
// taken is set. A directory is made there, its metadata set last. A file or
// a link is made beside its path first, in the same directory, so it gets
// what that directory gives a new entry, as tar extracting there gives it:
// its SELinux type, its default ACL. It is then renamed into place, which
// replaces a running program without writing it.
func (in *installer) place(e *extracted, taken bool) error {
	if placeHook != nil {
		if err := placeHook(e.Path); err != nil {
			return err
		}
	}
	if e.Type == "dir" {
		if taken {
			if err := in.setAside(e.Path); err != nil {
				return err
			}
		}
		d, err := in.t.mkdir(e.Path)
		if err != nil {
			return err
		}
		defer d.Close()
		in.undo = append(in.undo, func() error { return in.t.remove(e.Path) })
		in.dirs = append(in.dirs, *e)
		return in.t.fail(d.Chown(e.UID, e.GID), e.Path)
	}
	d, name, err := in.t.parent(e.Path)
	if err != nil {
		return in.t.fail(err, e.Path)
	}
	defer d.Close()
	tmp := fdPath(d, tempName())
	err = in.make(e, tmp)
	if err == nil && taken {
		err = in.setAside(e.Path)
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
// link of a file placed already with the same owner and mode, as a link to
// that file. An edited file is made anew, too: whoever had it may still have it
// open.
func (in *installer) make(e *extracted, tmp string) error {
	if e.Type == "symlink" {
		if err := os.Symlink(e.Target, tmp); err != nil {
			return in.t.fail(err, e.Path)
		}
		return in.t.fail(chownLink(tmp, e.UID, e.GID), e.Path)
	}
	src, err := in.source(e)
	if err != nil {
		return err
	}
	defer src.Close()
	sfi, err := src.Stat()
	if err != nil {
		return err
	}
	ino := statOf(sfi).Ino
	if first := in.placed[ino]; first != nil && first.UID == e.UID && first.GID == e.GID && first.Mode == e.Mode {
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

// source opens the content of the new file e: the archive's, in the scratch
// directory, or that of the edited file there now. That goes to a new owner
// only where ownTree would give it to them.
func (in *installer) source(e *extracted) (*os.File, error) {
	if !e.edited {
		return in.scratch.Open(e.Path)
	}
	d, name, err := in.t.parent(e.Path)
	if err != nil {
		return nil, in.t.fail(err, e.Path)
	}
	defer d.Close()
	f, err := openAt(int(d.Fd()), name, 0, in.t.path(e.Path))
	if err != nil {
		return nil, err
	}
	var now treeEntry
	err = unix.Fstat(int(f.Fd()), &now.stat)
	if err == nil {
		err = unix.Fstat(int(d.Fd()), &now.parent)
	}
	if err != nil {
		err = in.t.fail(err, e.Path)
	} else if int(now.stat.Uid) != e.UID {
		if why := refuseGive(now, e.UID, accountGroups(e.UID, e.GID)); why != "" {
			err = fmt.Errorf("%s was changed by hand and is %s's, and %s: tend does not give it to %s, since someone could have moved it there; remove it, or change its owner by hand",
				in.t.path(e.Path), userName(now.stat.Uid), why, userName(uint32(e.UID)))
		}
	}
	if err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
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

// setAside moves what is at rel into asideName, under a name of its own.
func (in *installer) setAside(rel string) error {
	in.n++
	to := path.Join(asideName, strconv.Itoa(in.n))
	if err := in.t.rename(rel, to); err != nil {
		return err
	}
	in.undo = append(in.undo, func() error { return in.t.rename(to, rel) })
	return nil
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
		d, err := in.t.mkdir(rel)
		if err != nil {
			return err
		}
		defer d.Close()
		return in.t.fail(chownDir(d, uid, gid, mode), rel)
	})
	return nil
}

// fdPath names the entry name of the open directory d without the
// directory's path: /proc/self/fd/<n>/<name>.
func fdPath(d *os.File, name string) string { return fdDir(d) + "/" + name }

// statOf is the stat structure behind fi.
func statOf(fi fs.FileInfo) *syscall.Stat_t { return fi.Sys().(*syscall.Stat_t) }

// removeExtracted deletes the entries tend extracted into dir, at the entry
// at, which it did not make, keeping what others manage, directories that
// were there before, and those that hold what someone else put there.
// Entries under something that is no longer a directory are not reached, so
// not deleted.
func removeExtracted(c *resource.Ctx, at *entry, dir string) error {
	m, err := readManifest(c, at.path)
	if err != nil || m == nil {
		return err
	}
	t, err := at.tree(dir)
	if err != nil {
		return err
	}
	defer t.Close()
	for _, e := range slices.Backward(m.Entries) {
		if e.Path == "." || e.Found || others(c, dir, e.Path, t.lstat) {
			continue
		}
		err := t.remove(e.Path)
		if err != nil && !errors.Is(err, errNotReached) && !errors.Is(err, fs.ErrNotExist) && !notEmpty(err) {
			return err
		}
	}
	return nil
}

// removeMade deletes dir, at the entry at, which tend made, with everything in it,
// except what resources that stay in the config manage under it and the
// directories on the way there: the path the archive moves to, when it is
// inside the old one, or another archive extracted into one of its
// directories. What records leaving the config manage there goes with it,
// whichever of them is removed first. A directory kept on the way to a
// path that is gone by then is removed too.
func removeMade(c *resource.Ctx, at *entry, dir string) error {
	if !stayingUnder(c, dir) {
		return at.removeAll()
	}
	t, err := at.tree(dir)
	if err != nil {
		return err
	}
	defer t.Close()
	if err := removeExcept(c, t, "."); err != nil {
		return err
	}
	if err := os.Remove(at.at()); !notEmpty(err) {
		return named(err, dir)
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
