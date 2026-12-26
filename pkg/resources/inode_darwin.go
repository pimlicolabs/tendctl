package resources

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"strings"

	"golang.org/x/sys/unix"
)

const (
	// The lock bits, as chflags sets them: the owner's and root's.
	lockFlags = unix.UF_IMMUTABLE | unix.UF_APPEND | unix.SF_IMMUTABLE | unix.SF_APPEND
	// What a rewrite keeps. The other flags are the system's.
	keptFlags = unix.UF_NODUMP | unix.UF_HIDDEN
)

// attributesWork is an error, as the attributes of a file or directory are the
// inode flags of Linux.
func attributesWork() error {
	return errors.New("attributes are inode flags of Linux, which macOS does not have: leave attributes out on macOS")
}

// fdFlags returns the inode flags of an open file. Each file has them.
func fdFlags(f *os.File) (flags uint32, ok bool, err error) {
	var st unix.Stat_t
	if err := unix.Fstat(int(f.Fd()), &st); err != nil {
		return 0, false, &fs.PathError{Op: "fstat", Path: f.Name(), Err: err}
	}
	return st.Flags, true, nil
}

// setFlags sets the bits in set and clears those in clear on f's inode.
func setFlags(f *os.File, set, clear uint32) error {
	cur, _, err := fdFlags(f)
	if err != nil {
		return err
	}
	want := (cur | set) &^ clear
	if want == cur {
		return nil
	}
	if err := unix.Fchflags(int(f.Fd()), int(want)); err != nil && !unsupported(err) {
		return &fs.PathError{Op: "chflags", Path: f.Name(), Err: err}
	}
	return nil
}

// lockedError is the one error for a path whose flags hold a lock bit, and
// nil when they hold none.
func lockedError(path string, flags uint32) error {
	var names []string
	for _, l := range []struct {
		bit  uint32
		name string
	}{{unix.UF_IMMUTABLE, "uchg"}, {unix.SF_IMMUTABLE, "schg"}, {unix.UF_APPEND, "uappnd"}, {unix.SF_APPEND, "sappnd"}} {
		if flags&l.bit != 0 {
			names = append(names, l.name)
		}
	}
	if names == nil {
		return nil
	}
	return fmt.Errorf("%s is locked (chflags %s): unlock it first, with chflags no%s", path, strings.Join(names, ","), strings.Join(names, ",no"))
}
