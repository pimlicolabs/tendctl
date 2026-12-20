package resources

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// setXattr sets an extended attribute.
func setXattr(path, name, value string) error {
	return syscall.Setxattr(path, name, []byte(value), 0)
}

// getXattr reads an extended attribute; a missing one is empty.
func getXattr(path, name string) (string, error) {
	buf := make([]byte, 4096)
	n, err := syscall.Getxattr(path, name, buf)
	if errors.Is(err, syscall.ENODATA) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("read %s of %s: %w", name, path, err)
	}
	return string(buf[:n]), nil
}

// xattrBuf calls get with a buffer large enough for its result: get is
// first asked for the size, and again while the value grows meanwhile.
func xattrBuf(get func(buf []byte) (int, error)) ([]byte, error) {
	for {
		n, err := get(nil)
		if err != nil || n == 0 {
			return []byte{}, err
		}
		buf := make([]byte, n)
		n, err = get(buf)
		if errors.Is(err, unix.ERANGE) {
			continue
		}
		if err != nil {
			return nil, err
		}
		return buf[:n], nil
	}
}

// xattrNames splits a listxattr result.
func xattrNames(list []byte) []string {
	var names []string
	for _, n := range bytes.Split(list, []byte{0}) {
		if len(n) > 0 {
			names = append(names, string(n))
		}
	}
	return names
}

// unsupported reports whether err says a filesystem does not take extended
// attributes, or this one.
func unsupported(err error) bool {
	return errors.Is(err, unix.ENOTSUP) || errors.Is(err, unix.EOPNOTSUPP)
}

// copyFdXattrs gives dst every extended attribute src has: ACLs, the
// SELinux label, user.* and file capabilities. An attribute only dst has
// stays; one dst's filesystem does not support is skipped, as cp -a does.
// name names src in errors.
func copyFdXattrs(dst, src *os.File, name string) error {
	list, err := xattrBuf(func(b []byte) (int, error) { return unix.Flistxattr(int(src.Fd()), b) })
	if unsupported(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("list the extended attributes of %s: %w", name, err)
	}
	for _, attr := range xattrNames(list) {
		v, err := xattrBuf(func(b []byte) (int, error) { return unix.Fgetxattr(int(src.Fd()), attr, b) })
		if errors.Is(err, unix.ENODATA) {
			continue
		}
		if err == nil {
			err = unix.Fsetxattr(int(dst.Fd()), attr, v, 0)
		}
		if err != nil && !unsupported(err) {
			return fmt.Errorf("keep %s of %s: %w", attr, name, err)
		}
	}
	return nil
}

// copyXattrs gives dst every extended attribute src has, without following
// either if it is a symlink: a directory's ACLs and label, a link's label.
// An attribute either filesystem does not support is skipped, as cp -a does.
func copyXattrs(src, dst string) error {
	list, err := xattrBuf(func(b []byte) (int, error) { return unix.Llistxattr(src, b) })
	if unsupported(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("list the extended attributes of %s: %w", src, err)
	}
	for _, attr := range xattrNames(list) {
		v, err := xattrBuf(func(b []byte) (int, error) { return unix.Lgetxattr(src, attr, b) })
		if errors.Is(err, unix.ENODATA) {
			continue
		}
		if err == nil {
			err = unix.Lsetxattr(dst, attr, v, 0)
		}
		if err != nil && !unsupported(err) {
			return fmt.Errorf("copy %s of %s: %w", attr, src, err)
		}
	}
	return nil
}

// linkModTime sets the modification time of the symlink at path itself,
// leaving its access time.
func linkModTime(path string, mtime time.Time) error {
	ts := []unix.Timespec{{Nsec: unix.UTIME_OMIT}, unix.NsecToTimespec(mtime.UnixNano())}
	if err := unix.UtimesNanoAt(unix.AT_FDCWD, path, ts, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return &os.PathError{Op: "utimensat", Path: path, Err: err}
	}
	return nil
}
