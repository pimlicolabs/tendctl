package resources

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"slices"

	"golang.org/x/sys/unix"
)

// setXattr sets an extended attribute of f.
func setXattr(f *os.File, name, value string) error {
	return unix.Fsetxattr(int(f.Fd()), name, []byte(value), 0)
}

// getXattr reads an extended attribute of f; a missing one is empty.
func getXattr(f *os.File, name string) (string, error) {
	v, err := xattrBuf(func(b []byte) (int, error) { return unix.Fgetxattr(int(f.Fd()), name, b) })
	if errors.Is(err, unix.ENODATA) {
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

// createdByTend reports whether the file at path, not followed if it is a
// symlink, carries markCreated's mark.
func createdByTend(path string) (bool, error) {
	e, err := walkTo(path)
	if err != nil {
		return false, err
	}
	defer e.Close()
	_, err = unix.Lgetxattr(e.at(), createdXattr, nil)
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
// filesystem does not support is skipped, as cp -a does. Without acls, src's
// ACLs stay behind, and dst keeps those it has. name names src in errors.
func copyFdXattrs(dst, src *os.File, name string, acls bool) error {
	names, err := listXattrs(func(b []byte) (int, error) { return unix.Flistxattr(int(src.Fd()), b) })
	if err != nil {
		return fmt.Errorf("list the extended attributes of %s: %w", name, err)
	}
	if !acls {
		names = slices.DeleteFunc(names, func(n string) bool { return slices.Contains(aclNames, n) })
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
	if !acls {
		return nil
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

// dropACLs leaves f, a file or directory, without ACLs. It keeps the mode's
// bits: the group's become its own, not a mask's.
func dropACLs(f *os.File) error {
	for _, acl := range aclNames {
		if err := unix.Fremovexattr(int(f.Fd()), acl); err != nil && !errors.Is(err, unix.ENODATA) && !unsupported(err) {
			return fmt.Errorf("remove %s from %s: %w", acl, f.Name(), err)
		}
	}
	return nil
}

// labelXattr is the extended attribute that holds the SELinux label. Unit
// tests, which cannot set it, use a user attribute in its place.
var labelXattr = "security.selinux"

// copyLinkLabel gives the link tend made at dst the SELinux label of what
// is at src, both paths through a descriptor, src's own inode, a link's or a
// file's. Nothing is copied when src is missing, has no label, or the
// filesystem has none.
func copyLinkLabel(src, dst string) error {
	label, err := linkLabel(src)
	if err != nil || label == "" {
		return err
	}
	f, err := openLink(dst)
	if err != nil {
		return fmt.Errorf("set the SELinux label of %s: %w", dst, err)
	}
	defer f.Close()
	// A descriptor of the link itself takes no fsetxattr; its path in /proc
	// leads to the link, and not on.
	if err := unix.Setxattr(fdDir(f), labelXattr, []byte(label), 0); err != nil {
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
