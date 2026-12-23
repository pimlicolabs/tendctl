package resources

import (
	"crypto/rand"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"
)

// errNotReached says that an entry of a tree is not reached: a directory
// above it is missing, or something else than a directory is there.
var errNotReached = errors.New("a directory above it is not a directory")

// tree reaches what is under a directory without following a symlink. Each
// directory on the way to an entry is opened inside the one before it with
// O_NOFOLLOW, and the entry is acted on through its directory, as
// /proc/self/fd/<n>/<name>. An entry under a link that someone put in place
// of one of the directories is not reached (errNotReached), whether the
// link points inside the tree or out of it, and a link swapped in while
// tend works is not followed either.
type tree struct {
	// dir is the directory as the config names it, for messages and for
	// what the config manages in it.
	dir string
	// real is where dir leads, with no link on the way.
	real string
	top  *os.File
}

// openTree opens dir, a directory and not a link to one, as walkTo reaches
// it.
func openTree(dir string) (*tree, error) {
	e, err := walkTo(dir)
	if err != nil {
		return nil, err
	}
	defer e.Close()
	return e.tree(dir)
}

// tree opens the directory at the entry as a tree; dir is what the config
// calls it.
func (e *entry) tree(dir string) (*tree, error) {
	f, err := e.openAsDir()
	if err != nil {
		return nil, err
	}
	return &tree{dir: dir, real: e.path, top: f}, nil
}

func (t *tree) Close() error { return t.top.Close() }

// path is rel's path as the config names it.
func (t *tree) path(rel string) string { return filepath.Join(t.dir, rel) }

// entry reaches rel; the caller closes it.
func (t *tree) entry(rel string) (*entry, error) {
	d, name, err := t.parent(rel)
	if err != nil {
		return nil, err
	}
	return &entry{dir: d, name: name, path: filepath.Join(t.real, rel)}, nil
}

// openDir opens the directory rel, "." being the tree's own.
func (t *tree) openDir(rel string) (*os.File, error) {
	if rel == "." || rel == "" {
		return os.Open(fdDir(t.top))
	}
	d := t.top
	parts := strings.Split(rel, "/")
	for i, name := range parts {
		next, err := os.OpenFile(fdPath(d, name), os.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW, 0)
		if d != t.top {
			d.Close()
		}
		switch {
		case errors.Is(err, fs.ErrNotExist), errors.Is(err, syscall.ENOTDIR), errors.Is(err, syscall.ELOOP):
			return nil, errNotReached
		case err != nil:
			return nil, t.fail(err, strings.Join(parts[:i+1], "/"))
		}
		d = next
	}
	return d, nil
}

// parent opens the directory rel is in and returns it with rel's name.
func (t *tree) parent(rel string) (*os.File, string, error) {
	dir, name := path.Split(rel)
	d, err := t.openDir(strings.TrimSuffix(dir, "/"))
	return d, name, err
}

// at runs f on rel's path through its directory, opened in the tree.
func (t *tree) at(rel string, f func(p string) error) error {
	d, name, err := t.parent(rel)
	if err != nil {
		return err
	}
	defer d.Close()
	return f(fdPath(d, name))
}

// lstat describes what is at rel, and is nil when nothing is or rel is not
// reached.
func (t *tree) lstat(rel string) (fs.FileInfo, error) {
	var fi fs.FileInfo
	err := t.at(rel, func(p string) (err error) {
		fi, err = lstatPlain(p)
		return err
	})
	if errors.Is(err, errNotReached) {
		return nil, nil
	}
	return fi, t.fail(err, rel)
}

// remove removes the file, link or empty directory at rel.
func (t *tree) remove(rel string) error {
	return t.fail(t.at(rel, os.Remove), rel)
}

// removeAll removes what is at rel with everything in it; nothing there, or
// rel not reached, is no error.
func (t *tree) removeAll(rel string) error {
	e, err := t.entry(rel)
	if errors.Is(err, errNotReached) {
		return nil
	}
	if err != nil {
		return err
	}
	defer e.Close()
	return e.removeAll()
}

// mkdir makes the directory rel, mode 0700, and opens it.
func (t *tree) mkdir(rel string) (*os.File, error) {
	e, err := t.entry(rel)
	if err != nil {
		return nil, t.fail(err, rel)
	}
	defer e.Close()
	d, err := e.mkdir(0o700)
	return d, t.fail(err, rel)
}

// rename moves from to to, both in the tree.
func (t *tree) rename(from, to string) error {
	err := t.at(from, func(src string) error {
		return t.at(to, func(dst string) error { return os.Rename(src, dst) })
	})
	return t.fail(err, from, path.Dir(to))
}

// dirMeta reads the owner, group and mode of the directory rel.
func (t *tree) dirMeta(rel string) (uid, gid int, mode fs.FileMode, err error) {
	d, err := t.openDir(rel)
	if err != nil {
		return 0, 0, 0, t.fail(err, rel)
	}
	defer d.Close()
	fi, err := d.Stat()
	if err != nil {
		return 0, 0, 0, t.fail(err, rel)
	}
	st := statOf(fi)
	return int(st.Uid), int(st.Gid), fi.Mode() & permBits, nil
}

// setDirMeta gives the directory rel an owner, a group and a mode, through
// the directory itself: a link put in its place is not followed.
func (t *tree) setDirMeta(rel string, uid, gid int, mode fs.FileMode) error {
	d, err := t.openDir(rel)
	if err != nil {
		return t.fail(err, rel)
	}
	defer d.Close()
	return t.fail(chownDir(d, uid, gid, mode), rel)
}

// chownDir gives the directory d an owner, a group and a mode.
func chownDir(d *os.File, uid, gid int, mode fs.FileMode) error {
	if err := d.Chown(uid, gid); err != nil {
		return err
	}
	return d.Chmod(mode)
}

// fail names rel by its path on the host in an error of an operation done
// through /proc/self/fd, and gives lockedError instead when rel, its
// directory or one of also is immutable or append-only.
func (t *tree) fail(err error, rel string, also ...string) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, errNotReached) {
		return fmt.Errorf("%s: %w", t.path(rel), err)
	}
	if errors.Is(err, fs.ErrPermission) {
		locked := []string{t.path(rel), t.path(path.Dir(rel))}
		for _, a := range also {
			locked = append(locked, t.path(a))
		}
		for _, p := range locked {
			if flags, ok, _ := readFlags(p); ok {
				if lerr := lockedError(p, flags); lerr != nil {
					return lerr
				}
			}
		}
	}
	return named(err, t.path(rel))
}

// lockedUnder returns lockedError for the first entry under the one at p, a
// path through a descriptor, itself included, that is immutable or
// append-only, or nil. path is p's own path, for the error.
func lockedUnder(p, path string) error {
	var locked error
	filepath.WalkDir(p, func(at string, d fs.DirEntry, err error) error {
		if err != nil || !d.IsDir() && !d.Type().IsRegular() {
			return nil
		}
		shown := path + strings.TrimPrefix(at, p)
		f, err := openAt(unix.AT_FDCWD, at, 0, shown)
		if err != nil {
			return nil
		}
		defer f.Close()
		if locked = refuseLockedFile(f); locked != nil {
			return filepath.SkipAll
		}
		return nil
	})
	return locked
}

// tempName is a name for an entry made beside the one it replaces, unlikely
// to be taken.
func tempName() string { return ".tend-new-" + rand.Text() }

// fdDir names the open directory d, /proc/self/fd/<n>.
func fdDir(d *os.File) string { return "/proc/self/fd/" + strconv.Itoa(int(d.Fd())) }
