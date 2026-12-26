package resources

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// dirOnly opens a directory only to reach what is in it: O_PATH needs no
// permission to list it, as an NFS home may refuse root.
const dirOnly = unix.O_PATH

// openItself opens what is at the entry, also a link, to look at it and to
// change its owner or label, not its content.
func (e *entry) openItself() (*os.File, error) {
	return openAt(int(e.dir.Fd()), e.name, unix.O_PATH, e.path)
}

// chownItself sets the owner and group of f, which openItself opened.
func chownItself(f *os.File, uid, gid int) error {
	if err := unix.Fchownat(int(f.Fd()), "", uid, gid, unix.AT_EMPTY_PATH); err != nil {
		return &fs.PathError{Op: "lchown", Path: f.Name(), Err: err}
	}
	return nil
}

// setModTime sets the modification time of the open file f, and leaves its
// access time.
func setModTime(f *os.File, t time.Time) error {
	mtime, err := unix.TimeToTimespec(t)
	if err != nil {
		return err
	}
	// With "" and AT_EMPTY_PATH, a kernel before 5.8 refuses it: the path in
	// /proc is that of the open file, whatever its name leads to by now.
	times := []unix.Timespec{{Nsec: unix.UTIME_OMIT}, mtime}
	if err := unix.UtimesNanoAt(unix.AT_FDCWD, fdPath(f), times, 0); err != nil {
		return &fs.PathError{Op: "chtimes", Path: f.Name(), Err: err}
	}
	return nil
}

// fdPath is a path of the open file f, whatever is at its name by now, for the
// calls that take no descriptor.
func fdPath(f *os.File) string { return fmt.Sprintf("/proc/self/fd/%d", f.Fd()) }

// changeTime is when the inode was last changed.
func changeTime(st *syscall.Stat_t) time.Time { return time.Unix(st.Ctim.Unix()) }

// mountID is the ID of the mount that f was opened on. st_dev does not tell
// a bind mount from what is around it, and statx, which has the ID too, only
// does from Linux 5.8 on.
func mountID(f *os.File) (string, error) {
	path := fmt.Sprintf("/proc/self/fdinfo/%d", f.Fd())
	info, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	for line := range strings.Lines(string(info)) {
		if id, ok := strings.CutPrefix(line, "mnt_id:"); ok {
			return strings.TrimSpace(id), nil
		}
	}
	return "", errors.New(path + " holds no mnt_id")
}

// hostMounts lists what is mounted on the host.
func hostMounts() ([]mounted, error) {
	content, err := os.ReadFile(mountinfoPath)
	if err != nil {
		return nil, err
	}
	var out []mounted
	for _, m := range parseMountinfo(content) {
		out = append(out, mounted{source: m.Source, point: m.Point})
	}
	return out, nil
}

// explained is err, the system's answer to something done at path: Linux's says
// enough.
func explained(err error, path string) error { return err }
