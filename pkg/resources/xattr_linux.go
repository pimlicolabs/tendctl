package resources

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"slices"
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

// createdXattr marks a file tend created, as long as the file lives: every
// rewrite keeps it (keepInode), and a file someone else puts in its place
// lacks it.
const createdXattr = "user.tend.created"

// markCreated marks f, a new file, as one tend created. A filesystem
// without user extended attributes, such as tmpfs on kernels before 6.6,
// leaves it unmarked.
func markCreated(f *os.File) error {
	if err := unix.Fsetxattr(int(f.Fd()), createdXattr, []byte("1"), 0); err != nil && !unsupported(err) {
		return fmt.Errorf("mark %s as created by tend: %w", f.Name(), err)
	}
	return nil
}

// createdByTend reports whether the file at path, not followed if it is a
// symlink, carries markCreated's mark.
func createdByTend(path string) (bool, error) {
	_, err := unix.Lgetxattr(path, createdXattr, nil)
	switch {
	case err == nil:
		return true, nil
	case errors.Is(err, unix.ENODATA) || unsupported(err):
		return false, nil
	}
	return false, fmt.Errorf("read %s of %s: %w", createdXattr, path, err)
}

// fdCreatedByTend reports whether f, opened through an os.Root, carries
// markCreated's mark: read from the descriptor, never from a path a user
// could swap.
func fdCreatedByTend(f *os.File) (bool, error) {
	_, err := unix.Fgetxattr(int(f.Fd()), createdXattr, nil)
	switch {
	case err == nil:
		return true, nil
	case errors.Is(err, unix.ENODATA) || unsupported(err):
		return false, nil
	}
	return false, fmt.Errorf("read %s of %s: %w", createdXattr, f.Name(), err)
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

// aclNames are the POSIX ACLs, which a new file or directory inherits from
// its directory's default ACL.
var aclNames = []string{"system.posix_acl_access", "system.posix_acl_default"}

// defaultACL reports whether the directory f has a default ACL, which what
// is made in it inherits; a filesystem without ACLs has none.
func defaultACL(f *os.File) (bool, error) {
	_, err := unix.Fgetxattr(int(f.Fd()), "system.posix_acl_default", nil)
	switch {
	case err == nil:
		return true, nil
	case errors.Is(err, unix.ENODATA) || unsupported(err):
		return false, nil
	}
	return false, fmt.Errorf("read the default ACL of %s: %w", f.Name(), err)
}

// inheritedACLs lists the ACLs in have, a copy's attributes, that want, the
// original's, lacks: the copy inherited them.
func inheritedACLs(have, want []string) []string {
	var out []string
	for _, acl := range aclNames {
		if slices.Contains(have, acl) && !slices.Contains(want, acl) {
			out = append(out, acl)
		}
	}
	return out
}

// listXattrs lists the extended attributes list returns, none when the
// filesystem takes none.
func listXattrs(list func(buf []byte) (int, error)) ([]string, error) {
	b, err := xattrBuf(list)
	if unsupported(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return xattrNames(b), nil
}

// copyFdXattrs gives dst every extended attribute src has: ACLs, the
// SELinux label, user.* and file capabilities. Another attribute only dst
// has stays, but dst's ACLs end as src's: one dst inherited from its
// directory's default ACL is removed when src has none. An attribute dst's
// filesystem does not support is skipped, as cp -a does. name names src in
// errors.
func copyFdXattrs(dst, src *os.File, name string) error {
	names, err := listXattrs(func(b []byte) (int, error) { return unix.Flistxattr(int(src.Fd()), b) })
	if err != nil {
		return fmt.Errorf("list the extended attributes of %s: %w", name, err)
	}
	for _, attr := range names {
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
	have, err := listXattrs(func(b []byte) (int, error) { return unix.Flistxattr(int(dst.Fd()), b) })
	if err != nil {
		return fmt.Errorf("list the extended attributes of the new %s: %w", name, err)
	}
	for _, acl := range inheritedACLs(have, names) {
		if err := unix.Fremovexattr(int(dst.Fd()), acl); err != nil && !errors.Is(err, unix.ENODATA) {
			return fmt.Errorf("keep %s without %s: %w", name, acl, err)
		}
	}
	return nil
}

// copyXattrs gives dst every extended attribute src has, without following
// either if it is a symlink: a directory's ACLs and label, a link's label.
// Another attribute only dst has stays, but dst's ACLs end as src's, as in
// copyFdXattrs. An attribute either filesystem does not support is skipped,
// as cp -a does.
func copyXattrs(src, dst string) error {
	names, err := listXattrs(func(b []byte) (int, error) { return unix.Llistxattr(src, b) })
	if err != nil {
		return fmt.Errorf("list the extended attributes of %s: %w", src, err)
	}
	for _, attr := range names {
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
	have, err := listXattrs(func(b []byte) (int, error) { return unix.Llistxattr(dst, b) })
	if err != nil {
		return fmt.Errorf("list the extended attributes of %s: %w", dst, err)
	}
	for _, acl := range inheritedACLs(have, names) {
		if err := unix.Lremovexattr(dst, acl); err != nil && !errors.Is(err, unix.ENODATA) {
			return fmt.Errorf("copy %s without %s: %w", src, acl, err)
		}
	}
	return nil
}

// labelXattr is the extended attribute that holds the SELinux label. Unit
// tests, which cannot set it, use a user attribute in its place.
var labelXattr = "security.selinux"

// copyLinkLabel gives the link dst the SELinux label of src, not
// following either: the label of src's own inode, a link's or a file's.
// Nothing is copied when src is missing, has no label, or the filesystem
// has none.
func copyLinkLabel(src, dst string) error {
	label, err := xattrBuf(func(b []byte) (int, error) { return unix.Lgetxattr(src, labelXattr, b) })
	switch {
	case errors.Is(err, unix.ENOENT) || errors.Is(err, unix.ENODATA) || unsupported(err):
		return nil
	case err != nil:
		return fmt.Errorf("read the SELinux label of %s: %w", src, err)
	case len(label) == 0:
		return nil
	}
	if err := unix.Lsetxattr(dst, labelXattr, label, 0); err != nil {
		return fmt.Errorf("set the SELinux label of %s: %w", dst, err)
	}
	return nil
}

// linkLabel is the SELinux label of path's own inode, not following a
// link; "" when path is missing, has no label, or its filesystem has none.
func linkLabel(path string) (string, error) {
	label, err := xattrBuf(func(b []byte) (int, error) { return unix.Lgetxattr(path, labelXattr, b) })
	switch {
	case errors.Is(err, unix.ENOENT) || errors.Is(err, unix.ENODATA) || unsupported(err):
		return "", nil
	case err != nil:
		return "", fmt.Errorf("read the SELinux label of %s: %w", path, err)
	}
	return string(label), nil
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
