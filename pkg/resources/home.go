package resources

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/pimlicolabs/tendctl/pkg/resource"
)

// account is a user's passwd entry: what a type needs to work in their home.
type account struct {
	Name, Home string
	// UID is the user's, GID their primary group's.
	UID, GID int
}

// lookupAccount reads name's passwd entry through NSS, so users of sssd or
// LDAP count. Not there: exists false, no error. A uid or gid that is not a
// number is an error.
func lookupAccount(c *resource.Ctx, name string) (a account, exists bool, err error) {
	f, ok, err := getentEntry(c, "passwd", name, 7)
	if err != nil || !ok {
		return account{}, false, err
	}
	a, err = passwdAccount(f)
	return a, err == nil, err
}

// passwdAccount is the account of a passwd entry's seven fields.
func passwdAccount(f []string) (account, error) {
	uid, err := parseID(f[2])
	if err != nil {
		return account{}, fmt.Errorf("passwd entry of %s: %w", f[0], err)
	}
	gid, err := parseID(f[3])
	if err != nil {
		return account{}, fmt.Errorf("passwd entry of %s: %w", f[0], err)
	}
	return account{Name: f[0], Home: f[5], UID: uid, GID: gid}, nil
}

// openHome opens a's home directory as an os.Root, through which every
// path in it is resolved without leaving it; the caller closes it. A home
// that is not an absolute path, is missing or is not a directory gives
// exists false and no error. A link on the way to it is followed as walk
// follows it.
func openHome(a account) (r *os.Root, exists bool, err error) {
	if !filepath.IsAbs(a.Home) {
		return nil, false, nil
	}
	r, err = openRoot(filepath.Clean(a.Home))
	if isGone(err) {
		return nil, false, nil
	}
	return r, err == nil, err
}

// maxHomeFile is the largest file readFileIn and editFileIn take: a file
// in a home is the user's to fill, and tend reads it whole.
const maxHomeFile = 16 << 20

// escapes reports whether err is os.Root's refusal of a path, or a link,
// that is absolute or leads out of the root. os does not export it.
func escapes(err error) bool {
	for e := err; e != nil; e = errors.Unwrap(e) {
		if e.Error() == "path escapes from parent" {
			return true
		}
	}
	return false
}

// leadsOutside is the error for path, in the home r, leading out of it.
func leadsOutside(r *os.Root, path string) error {
	return fmt.Errorf("%s leads outside %s: tend follows only relative links inside the home", path, r.Name())
}

// openFileIn opens the regular file name inside r for reading, following
// relative links inside r, without blocking on a FIFO. f is nil when
// nothing is there, also when a directory on the way is missing or not a
// directory. path names the file in errors.
func openFileIn(r *os.Root, name, path string) (*os.File, error) {
	f, err := r.OpenFile(name, os.O_RDONLY|syscall.O_NONBLOCK|syscall.O_NOCTTY, 0)
	switch {
	case errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR):
		return nil, nil
	case escapes(err):
		return nil, leadsOutside(r, path)
	case err != nil:
		return nil, err
	}
	fi, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, err
	}
	if !fi.Mode().IsRegular() {
		f.Close()
		return nil, fmt.Errorf("%s is not a regular file", path)
	}
	if err := refuseHardLinksIn(r, f, name, path); err != nil {
		f.Close()
		return nil, err
	}
	if fi.Size() > maxHomeFile {
		f.Close()
		return nil, fmt.Errorf("%s is larger than 16 MiB", path)
	}
	return f, nil
}

// refuseHardLinksIn is refuseHardLinks for the file f, open at name in r, unless
// r is root's own, such as /root. path names it in errors.
func refuseHardLinksIn(r *os.Root, f *os.File, name, path string) error {
	d, err := r.Stat(".")
	if err != nil {
		return err
	}
	if st := statOf(d); st.Uid != 0 {
		return refuseHardLinks(f, path, userName(st.Uid)+" owns "+r.Name(), func() (fs.FileInfo, error) { return r.Stat(name) })
	}
	return nil
}

// readAllIn reads f, opened by openFileIn, refusing it if it grew past
// maxHomeFile since.
func readAllIn(f *os.File, path string) ([]byte, error) {
	b, err := io.ReadAll(io.LimitReader(f, maxHomeFile+1))
	if err != nil {
		return nil, err
	}
	if len(b) > maxHomeFile {
		return nil, fmt.Errorf("%s is larger than 16 MiB", path)
	}
	return b, nil
}

// readFileIn is readText confined to r: it reads the regular file name,
// following relative links inside r. exists is false when nothing is
// there, also when a directory on the way is missing or not a directory.
// An absolute link, or one leading out of r, a file that is not regular
// (a FIFO fails at once) and a file over 16 MiB are errors.
func readFileIn(r *os.Root, name string) (content []byte, exists bool, err error) {
	path := filepath.Join(r.Name(), name)
	f, err := openFileIn(r, name, path)
	if err != nil || f == nil {
		return nil, false, err
	}
	defer f.Close()
	content, err = readAllIn(f, path)
	if err != nil {
		return nil, false, err
	}
	return content, true, nil
}

// openNoFollowIn opens name inside r for reading as open(2) with O_NOFOLLOW
// does: the directories on the way are resolved inside r as readFileIn and
// editFileIn resolve them, relative links inside r followed, but a link at
// the last component gives ELOOP. os.Root itself follows a link there even
// when O_NOFOLLOW is asked. So the file editFileIn wrote behind a linked
// directory is reached, and a link put in its place is not followed. A
// FIFO does not block it; a socket gives ENXIO. A link on the way that
// leads out of r, and a name that is not local to r (filepath.IsLocal),
// such as "../x", or that ends in "..", are os.Root's "path escapes from
// parent" error.
func openNoFollowIn(r *os.Root, name string) (*os.File, error) {
	path := filepath.Join(r.Name(), name)
	if !filepath.IsLocal(name) || baseIn(name) == ".." {
		return nil, &fs.PathError{Op: "openat", Path: path, Err: errors.New("path escapes from parent")}
	}
	d, err := r.OpenFile(dirIn(name), os.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NONBLOCK|syscall.O_NOCTTY, 0)
	if err != nil {
		return nil, err
	}
	defer d.Close()
	return openAt(int(d.Fd()), baseIn(name), 0, path)
}

// maxLinks is how many links resolveIn follows, as os.Root and POSIX's
// minimum SYMLOOP_MAX.
const maxLinks = 8

// resolveIn follows the links that name's final component is, inside r,
// and returns the name of what they lead to: a file, or nothing yet. A
// link's target replaces the component, uncleaned, so os.Root resolves a
// ".." in it after the links before it, as the kernel does. path names
// name in errors.
func resolveIn(r *os.Root, name, path string) (string, error) {
	for range maxLinks {
		fi, err := r.Lstat(name)
		switch {
		case errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR):
			return name, nil
		case escapes(err):
			return "", leadsOutside(r, path)
		case err != nil:
			return "", err
		case fi.Mode()&fs.ModeSymlink == 0:
			return name, nil
		}
		target, err := r.Readlink(name)
		if err != nil {
			return "", err
		}
		if strings.HasPrefix(target, "/") {
			return "", leadsOutside(r, path)
		}
		name = dirIn(name) + "/" + target
	}
	return "", &fs.PathError{Op: "open", Path: path, Err: syscall.ELOOP}
}

// dirIn and baseIn split a name inside an os.Root at its last "/",
// uncleaned: path.Dir would clean "a/../b" to ".", though a may be a link.
func dirIn(name string) string {
	if i := strings.LastIndex(name, "/"); i >= 0 {
		return name[:i]
	}
	return "."
}

func baseIn(name string) string {
	return name[strings.LastIndex(name, "/")+1:]
}

// editFileIn is editFile confined to r. It replaces the file name, with
// the links of its final component followed inside r, with what edit
// returns for its content, atomically, keeping uid, gid, mode, xattrs,
// label and flags. A missing file reaches edit as nil and is created with
// create's ids and mode and marked as tend's (markCreated), or is an error
// when create is nil. Unchanged bytes are not written. On EBUSY it writes
// in place. A write to an immutable or append-only file or directory is
// refused, an edit that changes nothing is not; readFileIn's errors are
// refused too. Every step goes through r and descriptors, so a user who
// swaps links meanwhile only redirects tend within the home.
func editFileIn(r *os.Root, name string, create *idMeta, edit func(old []byte) ([]byte, error)) (created bool, err error) {
	path := filepath.Join(r.Name(), name)
	// A link stays a link: its target is what gets replaced.
	target, err := resolveIn(r, name, path)
	if err != nil {
		return false, err
	}
	f, err := openFileIn(r, target, path)
	if err != nil {
		return false, err
	}
	return replaceFileIn(r, target, path, f, create, nil, edit)
}

// replaceFileIn is editFileIn's write: f holds open the regular file at
// target inside r, or is nil when nothing is there, and target gets what
// edit returns for f's content, as editFileIn describes, through a new
// file renamed onto it: whatever is at target by then, such as a link, is
// replaced, never followed. path names the file in errors. f is closed.
//
// own, when it is not nil, changes the new file before it is at target, such as
// its owner: by name, the user whose directory it is in could have a file of
// root's there by then. The file is then written also when edit changes nothing.
func replaceFileIn(r *os.Root, target, path string, f *os.File, create *idMeta, own func(*os.File) error, edit func(old []byte) ([]byte, error)) (created bool, err error) {
	var old []byte
	var fi os.FileInfo
	if f == nil {
		if create == nil {
			return false, fmt.Errorf("%s does not exist", path)
		}
	} else {
		defer f.Close()
		if fi, err = f.Stat(); err != nil {
			return false, err
		}
		if err := refuseHardLinksIn(r, f, target, path); err != nil {
			return false, err
		}
		if old, err = readAllIn(f, path); err != nil {
			return false, err
		}
	}
	content, err := edit(old)
	if err != nil {
		return false, err
	}
	if f != nil && own == nil && bytes.Equal(old, content) {
		return false, nil
	}
	// As editFile: a lock refuses writes, not edits that change nothing.
	if f != nil {
		if err := refuseLockedFile(f); err != nil {
			return false, err
		}
	}
	dir := dirIn(target)
	if err := refuseLockedIn(r, dir); err != nil {
		return false, err
	}

	var suffix [8]byte
	if _, err := rand.Read(suffix[:]); err != nil {
		return false, err
	}
	tmpName := dir + "/." + baseIn(target) + ".tend-" + hex.EncodeToString(suffix[:])
	tmp, err := r.OpenFile(tmpName, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return false, err
	}
	defer r.Remove(tmpName)
	defer tmp.Close()
	// Owner and mode while the file is empty; chown clears setuid, so the
	// mode comes after it. A new file gets its directory's label.
	if f != nil {
		st := fi.Sys().(*syscall.Stat_t)
		if err := tmp.Chown(int(st.Uid), int(st.Gid)); err != nil {
			return false, err
		}
		if err := tmp.Chmod(fi.Mode() & permBits); err != nil {
			return false, err
		}
		// The very file r opened, never a path the user could swap.
		if err := keepInode(tmp, f, 0, true); err != nil {
			return false, err
		}
	} else {
		if err := tmp.Chown(create.UID, create.GID); err != nil {
			return false, err
		}
		if err := tmp.Chmod(create.Mode); err != nil {
			return false, err
		}
		if err := markCreated(tmp); err != nil {
			return false, err
		}
	}
	if own != nil {
		if err := own(tmp); err != nil {
			return false, err
		}
	}
	if _, err := tmp.Write(content); err != nil {
		return false, err
	}
	if err := tmp.Sync(); err != nil {
		return false, err
	}
	if err := tmp.Close(); err != nil {
		return false, err
	}
	err = r.Rename(tmpName, target)
	if errors.Is(err, syscall.EBUSY) {
		// A bind-mounted file: write it in place, so the inode keeps its
		// metadata and label.
		err = writeInPlaceIn(r, target, content)
	}
	if err != nil {
		return false, err
	}
	return f == nil, nil
}

// refuseLockedIn is refuseLockedDir for the directory dir inside r.
// Nothing there passes: the write fails with its own error.
func refuseLockedIn(r *os.Root, dir string) error {
	d, err := r.Open(dir)
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
		return nil
	}
	if err != nil {
		return err
	}
	defer d.Close()
	return refuseLockedFile(d)
}

// writeInPlaceIn is writeInPlace for name inside r.
func writeInPlaceIn(r *os.Root, name string, content []byte) error {
	w, err := r.OpenFile(name, os.O_WRONLY|os.O_TRUNC, 0)
	if err != nil {
		return err
	}
	if _, err := w.Write(content); err != nil {
		w.Close()
		return err
	}
	if err := w.Sync(); err != nil {
		w.Close()
		return err
	}
	return w.Close()
}

// ensureSSHDir makes .ssh in r, the user's home, when nothing is there:
// 0700, owned by the user and their primary group, and marked as tend's
// (markCreated), so a removal can tell it made it; its SELinux label comes
// from policy (ssh_home_t). An existing directory, or a link to one inside
// the home, is left alone (created false). Anything else is an error. On a
// failure it removes what it made.
func ensureSSHDir(r *os.Root, a account) (created bool, err error) {
	notDir := fmt.Errorf("%s is not a directory", filepath.Join(r.Name(), ".ssh"))
	fi, err := r.Lstat(".ssh")
	switch {
	case errors.Is(err, fs.ErrNotExist):
	case err != nil:
		return false, err
	case fi.IsDir():
		return false, nil
	case fi.Mode()&fs.ModeSymlink != 0:
		fi, err := r.Stat(".ssh")
		switch {
		case escapes(err):
			return false, leadsOutside(r, filepath.Join(r.Name(), ".ssh"))
		case errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR):
			return false, notDir
		case err != nil:
			return false, err
		case fi.IsDir():
			return false, nil
		}
		return false, notDir
	default:
		return false, notDir
	}
	if err := r.Mkdir(".ssh", 0o700); err != nil {
		return false, err
	}
	if err := ownDir(r, ".ssh", a.UID, a.GID, 0o700); err != nil {
		if rerr := r.Remove(".ssh"); rerr != nil {
			return false, errors.Join(err, rerr)
		}
		return false, err
	}
	return true, nil
}

// ownDir gives the new directory name in r its owner and mode, and marks
// it as tend's, through its descriptor. The mode comes after the owner,
// and drops the setgid bit a directory inherits from a setgid parent.
func ownDir(r *os.Root, name string, uid, gid int, mode fs.FileMode) error {
	d, err := r.Open(name)
	if err != nil {
		return err
	}
	defer d.Close()
	if err := justMade(d, d.Name(), os.Geteuid()); err != nil {
		return err
	}
	if err := d.Chown(uid, gid); err != nil {
		return err
	}
	if err := d.Chmod(mode); err != nil {
		return err
	}
	return markCreated(d)
}
