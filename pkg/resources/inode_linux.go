package resources

import (
	"errors"
	"fmt"
	"os"

	"golang.org/x/sys/unix"
)

const (
	lockFlags = attrLocks                           // the lock bits
	keptFlags = FS_FL_USER_MODIFIABLE | FS_NOCOW_FL // what a rewrite keeps
)

// attributesWork is an error where the attributes of a file or directory cannot
// be managed.
func attributesWork() error { return nil }

// noFlags reports whether err says the filesystem has no inode flags, as
// /proc, NFS, FUSE and tmpfs before Linux 6.0.
func noFlags(err error) bool {
	return errors.Is(err, unix.ENOTTY) || errors.Is(err, unix.EOPNOTSUPP) || errors.Is(err, unix.EINVAL)
}

// fdFlags returns the inode flags of an open file; ok is false when its
// filesystem has none.
func fdFlags(f *os.File) (flags uint32, ok bool, err error) {
	v, err := unix.IoctlGetUint32(int(f.Fd()), unix.FS_IOC_GETFLAGS)
	switch {
	case noFlags(err):
		return 0, false, nil
	case err != nil:
		return 0, false, fmt.Errorf("read the inode flags of %s: %w", f.Name(), err)
	}
	return v, true, nil
}

// setFlags sets the bits in set and clears those in clear on f's inode:
// FS_IOC_GETFLAGS, FS_IOC_SETFLAGS only when the value changes, then a read
// back. A bit of set or clear that the filesystem did not take is an error.
func setFlags(f *os.File, set, clear uint32) error {
	fd := int(f.Fd())
	cur, err := unix.IoctlGetUint32(fd, unix.FS_IOC_GETFLAGS)
	if err != nil {
		return flagsError(f.Name(), set|clear, err)
	}
	want := (cur | set) &^ clear
	if want == cur {
		return nil
	}
	// The kernel reads an int, whatever the ioctl's declared size.
	if err := unix.IoctlSetPointerInt(fd, unix.FS_IOC_SETFLAGS, int(want)); err != nil {
		return flagsError(f.Name(), cur^want, err)
	}
	got, err := unix.IoctlGetUint32(fd, unix.FS_IOC_GETFLAGS)
	if err != nil {
		return flagsError(f.Name(), set|clear, err)
	}
	if lost := (got ^ want) & (set | clear); lost != 0 {
		return fmt.Errorf("%s: the filesystem did not keep flags %#x", f.Name(), lost)
	}
	return nil
}

// flagsError explains a failed change of the bits in changing.
func flagsError(name string, changing uint32, err error) error {
	switch {
	case noFlags(err):
		return fmt.Errorf("%s: the filesystem does not support inode flags %#x: %w", name, changing, err)
	case errors.Is(err, unix.EPERM) && changing&lockFlags != 0:
		return fmt.Errorf("%s: changing immutable or append_only needs the CAP_LINUX_IMMUTABLE capability, which containers do not have: %w", name, err)
	}
	return fmt.Errorf("%s: change inode flags %#x: %w", name, changing, err)
}

// lockedError is the one error for a path whose flags hold a lock bit, and
// nil when they hold none.
func lockedError(path string, flags uint32) error {
	what, letters := lockWords(flags)
	if what == "" {
		return nil
	}
	return fmt.Errorf("%s is %s (chattr +%s): clear the flag, or manage it with attributes on its file or directory resource", path, what, letters)
}
