package resources

import (
	"crypto/rand"
	"errors"
	"io/fs"
	"os"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// This file is what tend does to an entry (walk.go): the ...at system calls,
// which take the open directory and a name in it. They follow no link at the
// name, and no path leads them, so whatever is swapped above the directory
// changes nothing. Linux and macOS have the same ones.

// act runs one of those calls on the entry's directory, and names the entry in
// its error.
func (e *entry) act(op string, call func(dir int) error) error {
	dir := int(e.dir.Fd())
	err := call(dir)
	for err == unix.EINTR {
		err = call(dir)
	}
	if err != nil {
		return &fs.PathError{Op: op, Path: e.path, Err: explained(err, e.path)}
	}
	return nil
}

// openAt opens name in the directory dirfd, for reading unless flag says
// otherwise, never following a link at name (ELOOP, or ENOTDIR with
// O_DIRECTORY), nor blocking on a FIFO. A socket is ENXIO. path names it in
// errors.
func openAt(dirfd int, name string, flag int, path string) (*os.File, error) {
	flag |= unix.O_NOFOLLOW | unix.O_NONBLOCK | unix.O_NOCTTY | unix.O_CLOEXEC
	fd, err := unix.Openat(dirfd, name, flag, 0)
	for err == unix.EINTR {
		fd, err = unix.Openat(dirfd, name, flag, 0)
	}
	if err == unix.EOPNOTSUPP {
		err = unix.ENXIO // macOS's word for a socket
	}
	if err != nil {
		return nil, &fs.PathError{Op: "open", Path: path, Err: explained(err, path)}
	}
	return os.NewFile(uintptr(fd), path), nil
}

// lstat describes what is at the entry; nil when nothing is.
func (e *entry) lstat() (fs.FileInfo, error) {
	fi := &entryInfo{name: e.name}
	err := e.act("lstat", func(dir int) error { return unix.Fstatat(dir, e.name, &fi.st, unix.AT_SYMLINK_NOFOLLOW) })
	if isGone(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return fi, nil
}

// readlink is the target of the link at the entry.
func (e *entry) readlink() (string, error) { return readlinkAt(e.dir, e.name, e.path) }

// readlinkAt is the target of the link name in dir; path names it in errors.
func readlinkAt(dir *os.File, name, path string) (string, error) {
	for size := 256; ; size *= 2 {
		buf := make([]byte, size)
		n, err := unix.Readlinkat(int(dir.Fd()), name, buf)
		if err == unix.EINTR {
			continue
		}
		if err != nil {
			return "", &fs.PathError{Op: "readlink", Path: path, Err: err}
		}
		if n < size {
			return string(buf[:n]), nil
		}
	}
}

// symlink makes a link to target at the entry, where nothing may be.
func (e *entry) symlink(target string) error {
	return e.act("symlink", func(dir int) error { return unix.Symlinkat(target, dir, e.name) })
}

// hardlink makes the entry, where nothing may be, another hard link of to.
func (e *entry) hardlink(to *entry) error {
	return e.act("link", func(dir int) error { return unix.Linkat(int(to.dir.Fd()), to.name, dir, e.name, 0) })
}

// create makes an empty file at the entry, where nothing may be, that root
// alone can open, and opens it for reading and writing.
func (e *entry) create() (*os.File, error) {
	var fd int
	err := e.act("open", func(dir int) (err error) {
		fd, err = unix.Openat(dir, e.name, unix.O_RDWR|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0o600)
		return err
	})
	if err != nil {
		return nil, err
	}
	return os.NewFile(uintptr(fd), e.path), nil
}

// temp makes an empty file beside the entry, to be renamed onto it, and tmp,
// where that is, which shares e.dir: do not close it. Its name starts with a
// dot and contains one, so directories that skip such names, like sudoers.d,
// never read a half-written file.
func (e *entry) temp() (f *os.File, tmp *entry, err error) {
	return e.tempBy((*entry).createAlone)
}

// tempBy is temp, with create to make the file.
func (e *entry) tempBy(create func(*entry) (*os.File, error)) (f *os.File, tmp *entry, err error) {
	for {
		tmp = e.beside("." + e.name + ".tend-" + rand.Text()[:10])
		if f, err = create(tmp); err == nil {
			return f, tmp, nil
		}
		if !errors.Is(err, fs.ErrExist) {
			return nil, nil, named(err, e.path) // nobody knows the temporary name
		}
	}
}

// createAlone is create, where the file gets no rights from its directory that
// not only root decided on (makeAlone).
func (e *entry) createAlone() (*os.File, error) { return e.makeAlone((*entry).create) }

// rename moves what is at from onto the entry. Like os.Rename, it replaces no
// directory, also not an empty one.
func (e *entry) rename(from *entry) error {
	if fi, err := e.lstat(); err == nil && fi != nil && fi.IsDir() {
		return &fs.PathError{Op: "rename", Path: e.path, Err: syscall.EEXIST}
	}
	return e.act("rename", func(dir int) error { return unix.Renameat(int(from.dir.Fd()), from.name, dir, e.name) })
}

// unlink removes the file, the link or the empty directory at the entry.
func (e *entry) unlink() error {
	err := e.act("remove", func(dir int) error { return unix.Unlinkat(dir, e.name, 0) })
	if err == nil {
		return nil
	}
	derr := e.removeEmpty()
	if errors.Is(derr, syscall.ENOTDIR) {
		return err // it is no directory: why it stays
	}
	return derr
}

// removeEmpty removes the empty directory at the entry.
func (e *entry) removeEmpty() error {
	return e.act("remove", func(dir int) error { return unix.Unlinkat(dir, e.name, unix.AT_REMOVEDIR) })
}

// entryInfo is what entry.lstat says of an entry. os makes one only of a path or
// of an open file.
type entryInfo struct {
	name string
	st   unix.Stat_t
}

func (i *entryInfo) Name() string       { return i.name }
func (i *entryInfo) Size() int64        { return i.st.Size }
func (i *entryInfo) ModTime() time.Time { return time.Unix(i.st.Mtim.Unix()) }
func (i *entryInfo) IsDir() bool        { return i.Mode().IsDir() }
func (i *entryInfo) Sys() any           { return &i.st }

func (i *entryInfo) Mode() fs.FileMode {
	mode := unixMode(uint32(i.st.Mode))
	switch i.st.Mode & unix.S_IFMT {
	case unix.S_IFDIR:
		mode |= fs.ModeDir
	case unix.S_IFLNK:
		mode |= fs.ModeSymlink
	case unix.S_IFIFO:
		mode |= fs.ModeNamedPipe
	case unix.S_IFSOCK:
		mode |= fs.ModeSocket
	case unix.S_IFBLK:
		mode |= fs.ModeDevice
	case unix.S_IFCHR:
		mode |= fs.ModeDevice | fs.ModeCharDevice
	}
	return mode
}

// inodeStat is what a stat says that fs.FileInfo does not.
type inodeStat struct {
	Dev, Ino, Nlink uint64
	Uid, Gid        uint32
	Changed         time.Time // the inode last, such as its number of links
}

// statOf is what fi, of os or of entry.lstat, says of the inode.
func statOf(fi fs.FileInfo) inodeStat {
	if st, ok := fi.Sys().(*unix.Stat_t); ok {
		return inodeStat{Dev: uint64(st.Dev), Ino: st.Ino, Nlink: uint64(st.Nlink), Uid: st.Uid, Gid: st.Gid, Changed: time.Unix(st.Ctim.Unix())}
	}
	st := fi.Sys().(*syscall.Stat_t)
	return inodeStat{Dev: uint64(st.Dev), Ino: st.Ino, Nlink: uint64(st.Nlink), Uid: st.Uid, Gid: st.Gid, Changed: changeTime(st)}
}
