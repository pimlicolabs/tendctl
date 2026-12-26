package resources

import (
	"bytes"
	"errors"
	"fmt"
	"os"

	"golang.org/x/sys/unix"
)

// setXattr sets an extended attribute of f.
func setXattr(f *os.File, name, value string) error {
	return unix.Fsetxattr(int(f.Fd()), name, []byte(value), 0)
}

// getXattr reads an extended attribute of f; a missing one is empty.
func getXattr(f *os.File, name string) (string, error) {
	v, err := xattrBuf(func(b []byte) (int, error) { return unix.Fgetxattr(int(f.Fd()), name, b) })
	if errors.Is(err, errNoXattr) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("read %s of %s: %w", name, f.Name(), err)
	}
	return string(v), nil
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

// createdByTend reports whether the regular file or directory at path, not a
// link, carries markCreated's mark.
func createdByTend(path string) (bool, error) {
	e, err := walkTo(path)
	if err != nil {
		return false, err
	}
	defer e.Close()
	f, err := e.peek()
	if err != nil || f == nil {
		return false, err
	}
	defer f.Close()
	return fdCreatedByTend(f)
}

// fdCreatedByTend reports whether the open file f carries markCreated's mark:
// read from the descriptor, never from a path a user could swap.
func fdCreatedByTend(f *os.File) (bool, error) {
	_, err := unix.Fgetxattr(int(f.Fd()), createdXattr, nil)
	switch {
	case err == nil:
		return true, nil
	case errors.Is(err, errNoXattr) || unsupported(err):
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

// copyFdXattrs gives dst every extended attribute src has: the SELinux label,
// user.* and file capabilities. Another attribute only dst has stays, but with
// acls, dst's ACLs end as src's. An attribute dst's filesystem does not support
// is skipped, as cp -a does. Without acls, src's ACLs stay behind, and dst keeps
// those it has. name names src in errors.
func copyFdXattrs(dst, src *os.File, name string, acls bool) error {
	names, err := listXattrs(func(b []byte) (int, error) { return unix.Flistxattr(int(src.Fd()), b) })
	if err != nil {
		return fmt.Errorf("list the extended attributes of %s: %w", name, err)
	}
	for _, attr := range names {
		if isACL(attr) {
			continue
		}
		v, err := xattrBuf(func(b []byte) (int, error) { return unix.Fgetxattr(int(src.Fd()), attr, b) })
		if errors.Is(err, errNoXattr) {
			continue
		}
		if err == nil {
			err = unix.Fsetxattr(int(dst.Fd()), attr, v, 0)
		}
		if err != nil && !unsupported(err) && !systemXattr(attr, err) {
			return fmt.Errorf("keep %s of %s: %w", attr, name, err)
		}
	}
	if !acls {
		return nil
	}
	if err := copyACLs(dst, src); err != nil {
		return fmt.Errorf("keep the ACL of %s: %w", name, err)
	}
	return nil
}
