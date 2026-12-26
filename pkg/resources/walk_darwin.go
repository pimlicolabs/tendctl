package resources

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"
)

// dirOnly opens a directory only to reach what is in it: O_SEARCH needs no
// permission to list it.
const dirOnly = unix.O_SEARCH

// openItself opens what is at the entry, also a link, to look at it and to
// change its owner, not its content. O_SYMLINK, unlike O_NOFOLLOW, opens a link
// itself.
func (e *entry) openItself() (*os.File, error) {
	var fd int
	err := e.act("open", func(dir int) (err error) {
		fd, err = unix.Openat(dir, e.name, unix.O_RDONLY|unix.O_SYMLINK|unix.O_NONBLOCK|unix.O_NOCTTY|unix.O_CLOEXEC, 0)
		return err
	})
	if err != nil {
		return nil, err
	}
	return os.NewFile(uintptr(fd), e.path), nil
}

// chownItself sets the owner and group of f, which openItself opened.
func chownItself(f *os.File, uid, gid int) error { return f.Chown(uid, gid) }

// setModTime sets the modification time of the open file f, and leaves its
// access time.
func setModTime(f *os.File, t time.Time) error {
	mtime, err := unix.TimeToTimespec(t)
	if err != nil {
		return err
	}
	// golang.org/x/sys/unix has no fsetattrlist.
	list := unix.Attrlist{Bitmapcount: unix.ATTR_BIT_MAP_COUNT, Commonattr: unix.ATTR_CMN_MODTIME}
	_, _, errno := unix.Syscall6(unix.SYS_FSETATTRLIST, f.Fd(), uintptr(unsafe.Pointer(&list)),
		uintptr(unsafe.Pointer(&mtime)), unsafe.Sizeof(mtime), 0, 0)
	if errno != 0 {
		return &fs.PathError{Op: "chtimes", Path: f.Name(), Err: errno}
	}
	return nil
}

// changeTime is when the inode was last changed.
func changeTime(st *syscall.Stat_t) time.Time { return time.Unix(st.Ctimespec.Unix()) }

// mountID is the ID of the mount that f was opened on. macOS mounts a file
// system in one place, so the device tells.
func mountID(f *os.File) (string, error) {
	var st unix.Stat_t
	if err := unix.Fstat(int(f.Fd()), &st); err != nil {
		return "", &fs.PathError{Op: "fstat", Path: f.Name(), Err: err}
	}
	return strconv.Itoa(int(st.Dev)), nil
}

// hostMounts lists what is mounted on the host.
func hostMounts() ([]mounted, error) {
	var list []unix.Statfs_t
	for {
		n, err := unix.Getfsstat(nil, unix.MNT_NOWAIT)
		if err != nil {
			return nil, fmt.Errorf("list the mounts: %w", err)
		}
		list = make([]unix.Statfs_t, n+4) // room for what is mounted meanwhile
		if n, err = unix.Getfsstat(list, unix.MNT_NOWAIT); err != nil {
			return nil, fmt.Errorf("list the mounts: %w", err)
		}
		if n < len(list) {
			list = list[:n]
			break
		}
	}
	var out []mounted
	for _, m := range list {
		// The writable volume shows at / as well, through firm links.
		point := strings.TrimPrefix(unix.ByteSliceToString(m.Mntonname[:]), "/System/Volumes/Data/")
		if !strings.HasPrefix(point, "/") {
			point = "/" + point
		}
		out = append(out, mounted{source: unix.ByteSliceToString(m.Mntfromname[:]), point: point})
	}
	return out, nil
}

// refusal is an error of the system that does not say why it refuses root.
type refusal struct {
	err error
	why string
}

func (r *refusal) Error() string { return r.err.Error() + ": " + r.why }
func (r *refusal) Unwrap() error { return r.err }

// sipFlag marks what System Integrity Protection keeps from root.
const sipFlag = unix.SF_RESTRICTED

// explained is err, the system's answer to something done at path, with what
// macOS does not say: which of its protections refuses root there.
func explained(err error, path string) error {
	if err != unix.EROFS && err != unix.EPERM {
		return err
	}
	dir := path[:strings.LastIndexByte(path, '/')+1]
	if err == unix.EROFS {
		var on unix.Statfs_t
		if unix.Statfs(dir, &on) == nil && unix.ByteSliceToString(on.Mntonname[:]) == "/" {
			return &refusal{err, "macOS's system volume is sealed, and nobody can change it: use a place such as /opt, /usr/local or /Library"}
		}
		return err
	}
	if os.Geteuid() != 0 {
		return err
	}
	for _, p := range []string{path, filepath.Clean(dir)} {
		var st unix.Stat_t
		if unix.Lstat(p, &st) == nil && st.Flags&sipFlag != 0 {
			return &refusal{err, "macOS protects " + p + " from everybody, root too (System Integrity Protection)"}
		}
	}
	// What is private in a home. There is no way to ask macOS whether it is
	// this that refused.
	if names := pathNames(path); len(names) > 2 && names[0] == "Users" {
		switch names[2] {
		case "Desktop", "Documents", "Downloads", "Library", "Movies", "Music", "Pictures", ".Trash":
			return &refusal{err, "macOS may keep ~/" + names[2] + " from programs without Full Disk Access, also from root: allow it in System Settings, Privacy & Security, for the terminal that runs tend, or for remote users under Sharing, Remote Login"}
		}
	}
	return err
}
