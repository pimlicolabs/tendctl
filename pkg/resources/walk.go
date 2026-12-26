package resources

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"

	"github.com/pimlicolabs/tendctl/pkg/resource"
)

// tend runs as root, and manages paths in directories that belong to other
// users. The kernel follows every link in a path, so a user who puts one in
// their home could send a write, a chown or a removal of root's to any file
// of the host. So what tend reads, changes or deletes at a path of the
// config is reached by a walk (walkTo, walkToFile, walkToRecorded): from /,
// one directory at a time, each opened inside the one before without
// following a link, and then acted on through the last one's descriptor.
// Whatever is swapped on the way after that, the entry stays in the
// directory the walk reached.
//
// The walk follows a link itself, and only one that root alone can change:
// the link and every directory above it are root's, and nobody else can
// write them. So /etc/resolv.conf, /bin and /var/run lead where they lead,
// and a link in a user's home, or in /tmp, is refused, wherever it leads.

// entry is where a path leads: a name in a directory held open, whether
// something is there or not. Close it once done.
type entry struct {
	dir  *os.File
	name string // "." for / itself
	// path is the entry's own path, with no link on the way.
	path string
	// shared says who besides root can change what is at the entry, because
	// they can write its directory or one above it, such as "alice owns
	// /home/alice"; "" when nobody can.
	shared string
	// movable says who besides root can put something else in place of what
	// root has at the entry; "" when nobody can. It is shared, but for a
	// directory with the sticky bit, such as /tmp, where only an entry's
	// owner moves it.
	movable string
	// writable says who besides root can make entries in the entry's own
	// directory, also in a sticky one; "" when nobody can.
	writable string
	// inTree says that not only root can change what is in the tree that the
	// entry is in, or in its own directory there (tree.entry). It matters only
	// for the ACL that what is made here inherits.
	inTree bool
}

// links says which links a walk follows, of those root alone can change.
type links int

const (
	linksBefore links = iota // those on the way, not one at the path itself
	linksAll                 // one at the path itself too
	linksNone                // none: the path was resolved before
)

// linkError is a link the walk does not follow.
type linkError struct {
	path, target string
	// who can change the link besides root; "" when the path was to have no
	// link on the way.
	who string
}

func (e *linkError) Error() string {
	if e.who == "" {
		return fmt.Sprintf("%s is now a symbolic link", e.path)
	}
	return fmt.Sprintf("%s is a symbolic link that not only root can change (%s), so tend, which runs as root, does not follow it: if the link is meant to be there, manage its target, %q, by its own path; otherwise remove the link", e.path, e.who, e.target)
}

// walkTo walks to path, and does not follow a link at path itself.
func walkTo(path string) (*entry, error) { return walk(path, linksBefore) }

// walkToFile walks to the file path names, a link at path itself followed.
func walkToFile(path string) (*entry, error) { return walk(path, linksAll) }

// walkToRecorded walks to a path that had no link on the way when it was
// recorded: one there now is a linkError.
func walkToRecorded(path string) (*entry, error) { return walk(path, linksNone) }

// maxWalkLinks is the most links Linux follows for one path.
const maxWalkLinks = 40

// rootsAlone reports whether nobody but root can change what st describes:
// a link, or the entries of a directory. An ACL that lets someone write shows
// in the group's bits, its mask, on Linux; aclLetsChange finds one on macOS.
// Unit tests, which mostly run as another user, in /tmp, replace it.
var rootsAlone = func(st *unix.Stat_t) bool {
	return st.Uid == 0 && (st.Mode&unix.S_IFMT == unix.S_IFLNK || st.Mode&0o022 == 0)
}

// walkDir is a directory on the way.
type walkDir struct {
	f          *os.File
	name, path string
	// As entry's, of the entries in it.
	shared, movable, writable string
}

// walk is the walk described above. A directory missing on the way is
// fs.ErrNotExist, something else in its place ENOTDIR.
func walk(path string, follow links) (*entry, error) {
	if !filepath.IsAbs(path) {
		return nil, fmt.Errorf("path %q must be absolute", path)
	}
	top, err := openWalkDir(nil, "/")
	if err != nil {
		return nil, err
	}
	way := []*walkDir{top}
	defer func() {
		for _, d := range way {
			d.f.Close()
		}
	}()
	up := func() {
		way[len(way)-1].f.Close()
		way = way[:len(way)-1]
	}
	// at is the entry name of the last directory on the way, which it takes.
	at := func(name string) *entry {
		d := way[len(way)-1]
		way = way[:len(way)-1]
		return &entry{dir: d.f, name: name, path: filepath.Join(d.path, name), shared: d.shared, movable: d.movable, writable: d.writable}
	}
	todo := pathNames(path)
	for followed := 0; len(todo) > 0; {
		d, name, last := way[len(way)-1], todo[0], len(todo) == 1
		if name == ".." {
			if len(way) > 1 {
				up()
			}
			todo = todo[1:]
			continue
		}
		name = resource.OnDisk(int(d.f.Fd()), name)
		if last && follow != linksAll {
			return at(name), nil
		}
		if !last {
			next, err := openWalkDir(d, name)
			if err == nil {
				way, todo = append(way, next), todo[1:]
				continue
			}
			if !errors.Is(err, syscall.ENOTDIR) && !errors.Is(err, syscall.ELOOP) {
				return nil, err
			}
		}
		link := filepath.Join(d.path, name)
		var st unix.Stat_t
		err := unix.Fstatat(int(d.f.Fd()), name, &st, unix.AT_SYMLINK_NOFOLLOW)
		if last && (err == unix.ENOENT || err == nil && st.Mode&unix.S_IFMT != unix.S_IFLNK) {
			return at(name), nil
		}
		if err != nil {
			return nil, &fs.PathError{Op: "lstat", Path: link, Err: err}
		}
		if st.Mode&unix.S_IFMT != unix.S_IFLNK {
			return nil, &fs.PathError{Op: "open", Path: link, Err: syscall.ENOTDIR}
		}
		target, err := readlinkAt(d.f, name, link)
		if err != nil {
			return nil, err
		}
		switch {
		case follow == linksNone:
			return nil, &linkError{path: link, target: target}
		case d.shared != "":
			return nil, &linkError{path: link, target: target, who: d.shared}
		case !rootsAlone(&st):
			return nil, &linkError{path: link, target: target, who: userName(st.Uid) + " owns it"}
		}
		if followed++; followed > maxWalkLinks {
			return nil, &fs.PathError{Op: "open", Path: path, Err: syscall.ELOOP}
		}
		if filepath.IsAbs(target) {
			for len(way) > 1 {
				up()
			}
		}
		todo = append(pathNames(target), todo[1:]...)
	}
	// / itself, or a directory that a link ending in ".." leads to.
	if len(way) == 1 {
		return at("."), nil
	}
	name := way[len(way)-1].name
	up()
	return at(name), nil
}

// openWalkDir opens the directory name in d, not following a link; d nil
// opens /.
func openWalkDir(d *walkDir, name string) (*walkDir, error) {
	dirfd, path := unix.AT_FDCWD, name
	next := &walkDir{name: name}
	if d != nil {
		dirfd, path = int(d.f.Fd()), filepath.Join(d.path, name)
		next.shared, next.movable = d.shared, d.movable
	}
	next.path = path
	f, err := openAt(dirfd, name, dirOnly|unix.O_DIRECTORY, path)
	if err != nil {
		return nil, err
	}
	next.f = f
	var sticky bool
	if next.writable, sticky, err = changedBy(f, path); err != nil {
		f.Close()
		return nil, err
	}
	if next.writable == "" {
		return next, nil
	}
	if next.shared == "" {
		next.shared = next.writable
	}
	if next.movable == "" && !sticky {
		next.movable = next.writable
	}
	return next, nil
}

// whoChanges says who besides root can change the entries of the directory
// at path, which st describes.
func whoChanges(st *unix.Stat_t, path string) string {
	switch {
	case st.Uid != 0:
		return userName(st.Uid) + " owns " + path
	case st.Mode&0o002 != 0:
		return "every user can write " + path
	case st.Mode&0o020 == 0:
		return "an ACL lets others change " + path // on macOS, where it does not show in the mode
	}
	return "group " + groupName(st.Gid) + ", or an ACL's users, can write " + path
}

// pathNames splits a path into its names, without the empty ones and ".".
func pathNames(path string) []string {
	var names []string
	for _, n := range strings.Split(path, "/") {
		if n != "" && n != "." {
			names = append(names, n)
		}
	}
	return names
}

func (e *entry) Close() error { return e.dir.Close() }

// beside is another name in e's directory. It shares e.dir: do not close it.
func (e *entry) beside(name string) *entry {
	b := *e
	b.name, b.path = name, filepath.Join(filepath.Dir(e.path), name)
	return &b
}

// in is name in d, the directory e opened. Closing d closes it.
func (e *entry) in(d *os.File, name string) *entry {
	b := *e
	b.dir, b.name, b.path = d, name, filepath.Join(e.path, name)
	return &b
}

// open opens the regular file or directory at the entry, to read or change
// it. f is nil when there is none: a device or a FIFO is never opened, as that
// alone can act or block. A file with other hard links is refused where someone
// besides root could have linked it: it can be any file of the host, such as
// one of root's that they may not read.
func (e *entry) open() (*os.File, error) {
	f, err := e.peek()
	if err != nil || f == nil {
		return nil, err
	}
	if err := e.refuseHardLinks(f); err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}

func (e *entry) refuseHardLinks(f *os.File) error {
	if e.shared == "" {
		return nil
	}
	return refuseHardLinks(f, e.path, e.shared, e.lstat)
}

// refuseHardLinks is an error when the regular file f, open at path, has other
// hard links; who says who besides root could have made them, and look is
// statThere's.
func refuseHardLinks(f *os.File, path, who string, look func() (fs.FileInfo, error)) error {
	fi, err := f.Stat()
	if err != nil || !fi.Mode().IsRegular() {
		return err
	}
	if fi, err = statThere(f, path, look); err != nil {
		return err
	}
	if n := statOf(fi).Nlink; n > 1 {
		return fmt.Errorf("%s has %d hard links, and not only root could have made them (%s), so it can be a file from elsewhere: tend, which runs as root, does not touch it; put a copy in its place", path, n, who)
	}
	return nil
}

// statThere describes the open file f while it is at path, where look finds what
// is there by now, or nothing (nil, or isGone). The number of links that f alone
// tells says nothing: a user can drop theirs once tend has opened a file of
// root's, which then has one link again. Nor does look alone: the system finds the
// name first and counts then. So nothing may have changed since f was looked at,
// which the time of the last change tells. Linux tells that time in steps of some
// milliseconds: there fs.protected_hardlinks keeps users from linking such a file.
func statThere(f *os.File, path string, look func() (fs.FileInfo, error)) (fs.FileInfo, error) {
	for range 100 {
		was, err := f.Stat()
		if err != nil {
			return nil, err
		}
		is, err := look()
		if err != nil && !isGone(err) {
			return nil, err
		}
		if err != nil || is == nil || statOf(is).Dev != statOf(was).Dev || statOf(is).Ino != statOf(was).Ino {
			return nil, fmt.Errorf("%s was replaced while tend looked at it", path)
		}
		if statOf(is) == statOf(was) {
			return is, nil
		}
	}
	return nil, fmt.Errorf("%s keeps changing while tend looks at it", path)
}

// peek is open whatever other hard links a file has: only for what says
// nothing of its content, such as its flags.
func (e *entry) peek() (*os.File, error) {
	fi, err := e.lstat()
	if err != nil || fi == nil || !fi.Mode().IsRegular() && !fi.IsDir() {
		return nil, err
	}
	f, err := openAt(int(e.dir.Fd()), e.name, 0, e.path)
	// Something else can be there by now.
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ELOOP) || errors.Is(err, syscall.ENXIO) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if fi, err = f.Stat(); err != nil || !fi.Mode().IsRegular() && !fi.IsDir() {
		f.Close()
		return nil, err
	}
	return f, nil
}

// flags reads the inode flags of the regular file or directory at the
// entry, whatever other hard links it has. ok is false when there is none,
// or its filesystem has no flags.
func (e *entry) flags() (flags uint32, ok bool, err error) {
	f, err := e.peek()
	if err != nil || f == nil {
		return 0, false, err
	}
	defer f.Close()
	return fdFlags(f)
}

// openDir opens the entry's directory itself, to list it or read its flags.
func (e *entry) openDir() (*os.File, error) {
	return openAt(int(e.dir.Fd()), ".", unix.O_DIRECTORY, filepath.Dir(e.path))
}

// openAsDir opens the directory at the entry.
func (e *entry) openAsDir() (*os.File, error) {
	return openAt(int(e.dir.Fd()), e.name, unix.O_DIRECTORY, e.path)
}

// swappedBy says who besides root can put something else at the entry, whether
// something is there now or not; "" when nobody can. In a sticky directory
// what root has stays, but what is not there yet, or not root's, is for
// whoever can write there to make or swap.
func (e *entry) swappedBy() (string, error) {
	if e.movable != "" || e.writable == "" {
		return e.movable, nil
	}
	fi, err := e.lstat()
	if err != nil || fi != nil && statOf(fi).Uid == 0 {
		return "", err
	}
	return e.writable, nil
}

// mkdir makes a directory at the entry, with mode less the umask, and opens
// it. One that whoever can write there put in its place is refused: it could
// hold what is not theirs, and the caller fills it or gives it to someone.
func (e *entry) mkdir(mode fs.FileMode) (*os.File, error) {
	return e.makeAlone(func(at *entry) (*os.File, error) { return at.mkdirHere(mode) })
}

// mkdirHere is mkdir, where the directory first has the rights that it inherits.
func (e *entry) mkdirHere(mode fs.FileMode) (*os.File, error) {
	if err := e.act("mkdir", func(dir int) error { return unix.Mkdirat(dir, e.name, uint32(mode.Perm())) }); err != nil {
		return nil, err
	}
	d, err := e.openAsDir()
	if err != nil {
		return nil, err
	}
	uid, err := e.newOwner(d)
	if err == nil {
		// Before it is found empty: nobody can add to it after that.
		err = e.dropInherited(d, -1, mode)
	}
	if err == nil {
		err = justMade(d, e.path, uid)
	}
	if err != nil {
		d.Close()
		return nil, err
	}
	return d, nil
}

// newOwner is the uid that owns what tend makes in the entry's directory,
// where it made d: tend's own, or the one its filesystem gives everything, as
// vfat mounted with uid= does. That shows on a file made to look at.
func (e *entry) newOwner(d *os.File) (int, error) {
	me := os.Geteuid()
	if fi, err := d.Stat(); err != nil || int(statOf(fi).Uid) == me {
		return me, err
	}
	f, tmp, err := e.tempBy((*entry).create) // createAlone makes a directory, and asks this
	if err != nil {
		return 0, err
	}
	defer f.Close()
	defer tmp.unlink()
	// Whoever the file inherited rights for may have taken it.
	if err := e.dropInherited(f, me, 0o600); err != nil {
		return 0, err
	}
	fi, err := f.Stat()
	if err != nil {
		return 0, err
	}
	return int(statOf(fi).Uid), nil
}

// justMade is an error unless d, opened at path where tend just made a
// directory, can be that one: empty, and uid's, who owns what tend makes
// there.
func justMade(d *os.File, path string, uid int) error {
	fi, err := d.Stat()
	if err != nil {
		return err
	}
	if names, _ := d.Readdirnames(1); len(names) > 0 || !fi.IsDir() || int(statOf(fi).Uid) != uid {
		return fmt.Errorf("%s was replaced while tend made it", path)
	}
	return nil
}

// openLink opens the symbolic link tend made at the entry itself, to change its
// owner or label: by name, the user whose directory it is in could swap it for
// something else first, such as a hard link to a file of root's.
func (e *entry) openLink() (*os.File, error) {
	f, err := e.openItself()
	if err != nil {
		return nil, err
	}
	fi, err := statThere(f, e.path, e.lstat)
	if err == nil && (statOf(fi).Nlink != 1 || int(statOf(fi).Uid) != os.Geteuid()) {
		err = fmt.Errorf("%s was replaced while tend made it", e.path)
	}
	if err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}

// chownLink sets the owner and group of the symbolic link tend made at the
// entry, as openLink opens it.
func (e *entry) chownLink(uid, gid int) error {
	f, err := e.openLink()
	if err != nil {
		return err
	}
	defer f.Close()
	if fi, err := f.Stat(); err != nil || fi.Mode()&os.ModeSymlink == 0 {
		return errors.Join(err, fmt.Errorf("%s is not the link tend made", e.path))
	}
	return chownItself(f, uid, gid)
}

// isGone reports whether err says that nothing is at a path, also because
// something on the way is not a directory.
func isGone(err error) bool { return errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) }

// named gives an error of an operation on a file the path it was about, such as
// the one that a temporary file is to be renamed onto.
func named(err error, path string) error {
	var errno syscall.Errno
	if !errors.As(err, &errno) {
		return err
	}
	op := "access"
	if pe, ok := errors.AsType[*fs.PathError](err); ok {
		op = pe.Op
	} else if le, ok := errors.AsType[*os.LinkError](err); ok {
		op = le.Op
	}
	return &fs.PathError{Op: op, Path: path, Err: explained(errno, path)}
}

// swappable says who besides root could put something else at path, or make
// it or a directory missing above it; "" when nobody could. A command takes a
// path, which it follows wherever it leads by then, so root runs none on a
// path that someone else could swap.
func swappable(path string) (string, error) {
	e, err := walkToFile(path)
	if errors.Is(err, fs.ErrNotExist) && path != "/" {
		return swappable(filepath.Dir(path))
	}
	if err != nil {
		return "", err
	}
	defer e.Close()
	return e.swappedBy()
}

// refuseRootBuild refuses work by a command as root (uid 0) at path where
// someone else could put a link in its place. Another user's command only has
// that user's rights, wherever it is led.
func refuseRootBuild(path string, uid int) error {
	if uid != 0 {
		return nil
	}
	who, err := swappable(path)
	if err == nil && who != "" {
		err = fmt.Errorf("%s could be swapped for a link while root works in it (%s): set user to the user it is for, or choose a directory only root can change", path, who)
	}
	return err
}

// refuseRootWork is refuseRootBuild for work in the directory that is at path
// already: who can write that could swap what root runs there, such as a
// repository's hooks.
func refuseRootWork(path string, uid int) error {
	if err := refuseRootBuild(path, uid); err != nil || uid != 0 {
		return err
	}
	who, err := writableBy(path)
	if err == nil && who != "" {
		err = fmt.Errorf("root does not work in %s, as not only root decides what it would run there (%s): set user to the user it is for, or let only root write it", path, who)
	}
	return err
}

// writableBy says who besides root can change the entries of the directory
// path names; "" when nobody can, or no directory is there.
func writableBy(path string) (string, error) {
	e, err := walkToFile(path)
	if isGone(err) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	defer e.Close()
	d, err := openAt(int(e.dir.Fd()), e.name, dirOnly|unix.O_DIRECTORY, e.path)
	if isGone(err) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	defer d.Close()
	who, _, err := changedBy(d, path)
	return who, err
}

// changedBy says who besides root can change the entries of the directory d,
// open at path; "" when nobody can. sticky reports that they cannot put
// something else in place of what root has there.
func changedBy(d *os.File, path string) (who string, sticky bool, err error) {
	var st unix.Stat_t
	if err := unix.Fstat(int(d.Fd()), &st); err != nil {
		return "", false, &fs.PathError{Op: "fstat", Path: path, Err: err}
	}
	acl, err := aclLetsChange(d)
	if err != nil || rootsAlone(&st) && !acl {
		return "", false, err
	}
	return whoChanges(&st, path), st.Uid == 0 && st.Mode&unix.S_ISVTX != 0 && !acl, nil
}

// openRoot opens the directory at path, reached as walkToFile reaches it, as
// an os.Root whose Name is path. Nothing there, or no directory, is gone.
func openRoot(path string) (*os.Root, error) {
	e, err := walkToFile(path)
	if err != nil {
		return nil, err
	}
	defer e.Close()
	d, err := openAt(int(e.dir.Fd()), e.name, dirOnly|unix.O_DIRECTORY, e.path)
	if err != nil {
		return nil, err
	}
	defer d.Close()
	return rootOf(d, path)
}

// openRoot opens the directory at the entry as an os.Root whose Name is
// path.
func (e *entry) openRoot(path string) (*os.Root, error) {
	d, err := e.openAsDir()
	if err != nil {
		return nil, err
	}
	defer d.Close()
	return rootOf(d, path)
}

// rootOf opens the directory d, at path, as an os.Root whose Name is path.
func rootOf(d *os.File, path string) (*os.Root, error) {
	r, err := os.OpenRoot(path)
	if err != nil {
		return nil, err
	}
	// OpenRoot follows any link: what it opened must be d.
	want, err := d.Stat()
	if err == nil {
		var got fs.FileInfo
		if got, err = r.Stat("."); err == nil && !os.SameFile(want, got) {
			err = fmt.Errorf("%s changed while tend opened it", path)
		}
	}
	if err != nil {
		r.Close()
		return nil, err
	}
	return r, nil
}

// placed is the data of a resource that is deleted by its path: where Create
// found that path to lead. A link on the way may lead elsewhere by the time
// the resource is removed, such as /srv/app/current to the next release, and
// what is there is not what tend made.
type placed struct {
	// At is that path, with no link on the way, nor at its end when the
	// resource is in the file it names. Only a record from before this field
	// has none: the resource's own path then stands for it.
	At string `json:"at,omitempty"`
}

// MadeAt tells the engine what At is (resource.Placed).
func (d placed) MadeAt() string { return d.At }

// placeOf is the placed of what is at path, not following a link at path
// itself.
func placeOf(path string) (placed, error) {
	e, err := walkTo(path)
	if err != nil {
		return placed{}, err
	}
	defer e.Close()
	return e.placed(), nil
}

// madeAt runs make, a command's work at path, and gives the placed of path.
// The command takes the path, and follows it by itself: a link on the way that
// was moved meanwhile is an error, as what the command made may not be where
// path leads now, and the record would name what tend did not make.
func madeAt(path string, make func() error) (placed, error) {
	before, berr := placeOf(path)
	if err := make(); err != nil {
		return placed{}, err // it says so when the directory is missing
	}
	after, err := placeOf(path)
	if err := errors.Join(berr, err); err != nil {
		return placed{}, err
	}
	if !resource.SamePath(after.At, before.At) {
		return placed{}, fmt.Errorf("a link on the way to %s was moved while tend worked there, from %s to %s: apply again, and delete what tend left in the wrong one", path, before.path(path), after.path(path))
	}
	return after, nil
}

// placeOfFile is the placed of the file path names, a link at path itself
// followed.
func placeOfFile(path string) (placed, error) {
	e, err := walkToFile(path)
	if err != nil {
		return placed{}, err
	}
	defer e.Close()
	return e.placed(), nil
}

// placed records the entry's path, also when the config names it by that very
// path: it can name it by one through a link by the time it is removed.
func (e *entry) placed() placed { return placed{At: e.path} }

// name is what the config calls what was made at path: path, or, once a link
// on the way leads path elsewhere, where it was made.
func (d placed) name(path string) string {
	if d.At == "" {
		return path
	}
	if now, err := placeOf(path); err == nil && resource.SamePath(now.At, d.At) {
		return path
	}
	return d.At
}

// path is where what was made at path is.
func (d placed) path(path string) string {
	if d.At != "" {
		return d.At
	}
	return path
}

// reach walks to where the resource whose path is path was made, if what is
// there is still of the kind it has there, named what. e is nil when it is
// not, or nothing is there. Something else that took its place is not the
// resource's: it stays. So does what a link leads to that took the place of
// a directory on the way.
func (d placed) reach(c *resource.Ctx, path, what string, is func(fs.FileMode) bool) (*entry, error) {
	path = d.path(path)
	e, err := walkToRecorded(path)
	if link, ok := errors.AsType[*linkError](err); ok {
		c.Logf("keeping what %s leads to: %v", path, link)
		return nil, nil
	}
	if isGone(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	fi, err := e.lstat()
	if err != nil || fi == nil {
		e.Close()
		return nil, err
	}
	if !is(fi.Mode()) {
		e.Close()
		c.Logf("keeping %s: it is no longer a %s", path, what)
		return nil, nil
	}
	return e, nil
}
